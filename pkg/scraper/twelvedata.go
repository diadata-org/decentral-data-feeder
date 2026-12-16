package scraper

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/diadata-org/decentral-data-feeder/pkg/models"
	utils "github.com/diadata-org/decentral-data-feeder/pkg/utils"
	calendar "github.com/scmhub/calendar"
)

const (
	DIA_TICKER_SEPARATOR        = "-"
	TWELVEDATA_TICKER_SEPARATOR = "/"
	RWA_MARKET_SEPARATOR        = ","
	TWELVEDATA_CONFIG_PATH      = "rwaConfig.json"

	NyseOpen    dataType = "NyseOpen"
	Equities    dataType = "Equities"
	Fiat        dataType = "Fiat"
	Commodities dataType = "Commodities"
	ETF         dataType = "ETF"
)

var (
	twelvedataApiBaseString = utils.Getenv("TWELVEDATA_API_BASE_URL", "https://api.twelvedata.com")
	diadataApiBaseString    = "https://api.diadata.org/v1/"
)

type twelvedataAPIFXResponse struct {
	Symbol    string  `json:"symbol"`
	Rate      float64 `json:"rate"`
	Timestamp int64   `json:"timestamp"`
}

type twelvedataAPIStockResponse struct {
	Price string `json:"price"`
}

type twelvedataQuoteResponse struct {
	Symbol     string `json:"symbol"`
	Name       string `json:"name"`
	Timestamp  int64  `json:"last_quote_at"`
	Price      string `json:"close"`
	MarketOpen bool   `json:"is_market_open"`
}

type dataType string

type TwelvedataQuote struct {
	Symbol      string    `json:"Ticker"`
	Name        string    `json:"Name"`
	Price       float64   `json:"Price"`
	Time        time.Time `json:"Timestamp"`
	NYSEHoliday bool      `json:"Nyse_Holiday"`
	NYSEOpen    bool      `json:"Nyse_Open"`
	Type        dataType
	Source      string
}

type TwelvedataScraper struct {
	dataChannel        chan []byte
	updateDoneChannel  chan bool
	updateTicker       *utils.JitteredTicker
	configUpdateTicker *time.Ticker
	branchMarketConfig string
	configMu           sync.RWMutex
	stockSymbols       []string
	configLoaded       atomic.Bool
	stockMarketOpen    bool
	fXTickers          []string
	commodities        []string
	eTFs               []string
	apiKey             string
	dataFreshness      time.Duration
}

func NewTwelvedataScraper() *TwelvedataScraper {
	updateSeconds, err := strconv.ParseInt(utils.Getenv("TWELVEDATA_UPDATE_SECONDS", "30"), 10, 64)
	if err != nil {
		log.Error("Parse TWELVEDATA_UPDATE_SECONDS: ", err)
	}
	configUpdateSeconds, err := strconv.Atoi(utils.Getenv("TWELVEDATA_CONFIG_UPDATE_SECONDS", "86400"))
	if err != nil {
		log.Errorf("parse TWELVEDATA_CONFIG_UPDATE_SECONDS: %v", err)
		configUpdateSeconds = 86400
	}
	dataFreshnessSeconds, err := strconv.Atoi(utils.Getenv("TWELVEDATA_DATA_FRESHNESS_SECONDS", "300"))
	if err != nil {
		log.Errorf("parse TWELVEDATA_DATA_FRESHNESS_SECONDS: %v", err)
		dataFreshnessSeconds = 300
	}

	s := &TwelvedataScraper{
		updateTicker:       utils.NewPollTicker(time.Duration(updateSeconds) * time.Second),
		configUpdateTicker: time.NewTicker(time.Duration(configUpdateSeconds) * time.Second),
		apiKey:             utils.Getenv("TWELVEDATA_API_KEY", ""),
		branchMarketConfig: utils.Getenv("TWELVEDATA_BRANCH_MARKET_CONFIG", ""),
		dataFreshness:      time.Duration(dataFreshnessSeconds) * time.Second,
	}
	err = s.updateConfig(TWELVEDATA_CONFIG_PATH)
	if err != nil {
		// Not fatal: other scrapers run in the same process. Retried on the next poll.
		log.Errorf("Could not load Twelvedata configuration file: %v. Retrying on next update.", err)
	}

	s.dataChannel = make(chan []byte)
	s.updateDoneChannel = make(chan bool)

	go s.mainLoop()

	return s

}

// mainLoop runs in a goroutine until channel s is closed.
func (scraper *TwelvedataScraper) mainLoop() {

	// Routine that periodically fetches the config.
	go func() {
		for range scraper.configUpdateTicker.C {
			err := scraper.updateConfig(TWELVEDATA_CONFIG_PATH)
			if err != nil {
				log.Errorf("updateConfig %v", err)
			}
		}
	}()

	// Initial run.
	err := scraper.UpdateQuotations()
	if err != nil {
		log.Error(err)
	}
	scraper.updateDoneChannel <- true

	// Update every @twelvedataUpdateSeconds.
	for range scraper.updateTicker.C {
		err := scraper.UpdateQuotations()
		if err != nil {
			log.Error(err)
			continue
		}
		scraper.updateDoneChannel <- true
	}

}

// Update retrieves new coin information from the twelvedata API and stores it to influx
func (scraper *TwelvedataScraper) UpdateQuotations() error {
	if !scraper.configLoaded.Load() {
		if err := scraper.updateConfig(TWELVEDATA_CONFIG_PATH); err != nil {
			return fmt.Errorf("no Twelvedata configuration loaded: %w", err)
		}
	}
	// Snapshot, as the config is replaced concurrently.
	scraper.configMu.RLock()
	stocks, fxTickers, commodities, etfs := scraper.stockSymbols, scraper.fXTickers, scraper.commodities, scraper.eTFs
	scraper.configMu.RUnlock()

	nyseHoliday, marketTime, err := isMarketTime()
	if err != nil {
		log.Error("isMarketOpen: ", err)
	}
	if nyseHoliday {
		scraper.stockMarketOpen = false
	}

	// Check if markets are open.
	if !nyseHoliday && marketTime {
		scraper.stockMarketOpen = true
	} else {
		scraper.stockMarketOpen = false
	}

	// Send information on nyse open or closed.
	var quoteOpen TwelvedataQuote
	quoteOpen.Type = NyseOpen
	quoteOpen.NYSEHoliday = nyseHoliday
	quoteOpen.NYSEOpen = marketTime
	quoteOpen.Time = time.Now()
	quoteBytes, err := json.Marshal(quoteOpen)
	if err != nil {
		log.Error("marshal stock data: ", err)
	}
	scraper.dataChannel <- quoteBytes

	if scraper.stockMarketOpen {
		log.Infof("Executing stock data update for %v symbols", getNumSymbols(stocks))
		for _, symbol := range stocks {
			if symbol == "" {
				continue
			}

			quote, err := getRwaQuoteFromDia(symbol, "Equities")
			// Fetch data from twelvedata API in case diadata API fails or returns an empty quote,
			// and a twelvedata api key was provided.
			if (err != nil || quote.Price == 0) && scraper.apiKey != "" {
				log.Debugf("quote for %s not available in diadata api. Switch to twelvdata api.", symbol)
				quotation, err := scraper.getTwelveStockPrice(symbol)
				if err != nil {
					log.Errorf("getTwelveStockPrice for %s: %v. Skip update", symbol, err)
					continue
				}
				price, err := strconv.ParseFloat(quotation.Price, 64)
				if err != nil {
					log.Errorf("parse price for %s: %v. Skip update", symbol, err)
					continue
				}
				quote.Symbol = symbol
				quote.Price = price
				quote.Time = time.Now()
			} else if err != nil {
				continue
			}
			if quote.Price == 0 {
				log.Warnf("no valid price for %s from any source. Skip update.", symbol)
				continue
			}
			quote.Source = TWELVEDATA
			quote.Type = Equities

			fresh, over := utils.CheckFreshness(quote.Time, scraper.dataFreshness)
			if !fresh {
				log.Warnf("token %s timestamp is %v too old", quote.Symbol, over)
				continue
			}

			quoteBytes, err := json.Marshal(quote)
			if err != nil {
				log.Errorf("marshal stock data for %s: %v. Skip update", quote.Symbol, err)
				continue
			}
			scraper.dataChannel <- quoteBytes
		}
	} else {
		log.Info("Stock market closed. No updates.")
	}

	log.Infof("Executing fx data update for %v symbols", getNumSymbols(fxTickers))
	for _, ticker := range fxTickers {
		if ticker == "" {
			continue
		}

		quote, err := getRwaQuoteFromDia(ticker, "Fiat")
		if (err != nil || quote.Price == 0) && scraper.apiKey != "" {
			log.Debugf("quote for %s not available in diadata api. Switch to twelvdata api.", ticker)
			quotation, err := scraper.getTwelveFXData(ticker)
			if err != nil {
				log.Error("getTwelveFXData: ", err)
			}
			quote.Symbol = ticker
			quote.Price = quotation.Rate
			quote.Time = time.Unix(quotation.Timestamp, 0)
		} else if err != nil {
			continue
		}
		if quote.Price == 0 {
			log.Warnf("no valid price for %s from any source. Skip update.", ticker)
			continue
		}

		quote.Source = TWELVEDATA
		quote.Type = Fiat

		fresh, over := utils.CheckFreshness(quote.Time, scraper.dataFreshness)
		if !fresh {
			log.Warnf("token %s timestamp is %v too old", quote.Symbol, over)
			continue
		}

		quoteBytes, err := json.Marshal(quote)
		if err != nil {
			log.Errorf("marshal fx data for %s: %v. Skip update", quote.Symbol, err)
			continue
		}

		scraper.dataChannel <- quoteBytes
	}

	log.Infof("Executing commodities data update for %v symbols.", getNumSymbols(commodities))
	for _, ticker := range commodities {
		if ticker == "" {
			continue
		}

		quote, err := getRwaQuoteFromDia(ticker, "Commodities")
		if (err != nil || quote.Price == 0) && scraper.apiKey != "" {
			log.Debugf("quote for %s not available in diadata api. Switch to twelvdata api.", ticker)
			quotation, err := scraper.getTwelveQuote(ticker, true)
			if err != nil {
				log.Errorf("getTwelveCommoditiesData for %s: %v. Skip update", ticker, err)
				continue
			}

			price, err := strconv.ParseFloat(quotation.Price, 64)
			if err != nil {
				log.Errorf("parse price for %s: %v. Skip update", quotation.Symbol, err)
				continue
			}
			quote = TwelvedataQuote{
				Symbol: ticker,
				Price:  price,
				Time:   time.Unix(quotation.Timestamp, 0),
				Name:   quotation.Name,
			}
		} else if err != nil {
			continue
		}
		if quote.Price == 0 {
			log.Warnf("no valid price for %s from any source. Skip update.", ticker)
			continue
		}

		quote.Source = TWELVEDATA
		quote.Type = Commodities

		fresh, over := utils.CheckFreshness(quote.Time, scraper.dataFreshness)
		if !fresh {
			log.Warnf("token %s timestamp is %v too old", quote.Symbol, over)
			continue
		}

		quoteBytes, err := json.Marshal(quote)
		if err != nil {
			log.Errorf("marshal commodities data for %s: %v. Skip update", quote.Symbol, err)
			continue
		}
		scraper.dataChannel <- quoteBytes
	}

	log.Infof("Executing ETF data update for %v symbols", getNumSymbols(etfs))
	for _, ticker := range etfs {
		if ticker == "" {
			continue
		}

		quote, err := getRwaQuoteFromDia(ticker, "ETF")
		if (err != nil || quote.Price == 0) && scraper.apiKey != "" {
			log.Debugf("quote for %s not available in diadata api. Switch to twelvdata api.", ticker)
			quotation, err := scraper.getTwelveQuote(ticker, false)
			if err != nil {
				log.Errorf("getTwelveETFData for %s: %v. Skip update", ticker, err)
				continue
			}

			price, err := strconv.ParseFloat(quotation.Price, 64)
			if err != nil {
				log.Errorf("parse price for %s: %v. Skip update", quotation.Symbol, err)
				continue
			}
			quote = TwelvedataQuote{
				Symbol: ticker,
				Name:   quotation.Name,
				Price:  price,
				Time:   time.Unix(quotation.Timestamp, 0),
			}
		} else if err != nil {
			continue
		}
		if quote.Price == 0 {
			log.Warnf("no valid price for %s from any source. Skip update.", ticker)
			continue
		}

		fresh, over := utils.CheckFreshness(quote.Time, scraper.dataFreshness)
		if !fresh {
			log.Warnf("token %s timestamp is %v too old", quote.Symbol, over)
			continue
		}

		quote.Source = TWELVEDATA
		quote.Type = ETF

		quoteBytes, err := json.Marshal(quote)
		if err != nil {
			log.Errorf("marshal etf data for %s: %v. Skip update", quote.Symbol, err)
			continue
		}
		scraper.dataChannel <- quoteBytes
	}

	return nil

}

func (scraper *TwelvedataScraper) getTwelveFXData(symbol string) (fxRate twelvedataAPIFXResponse, err error) {
	var response []byte

	// Twelvedata api takes "/" as separator instead of "-".
	symbols := strings.Split(symbol, DIA_TICKER_SEPARATOR)
	if len(symbols) == 2 {
		symbol = symbols[0] + TWELVEDATA_TICKER_SEPARATOR + symbols[1]
	}

	apiURL := twelvedataApiBaseString + "/exchange_rate?symbol=" + symbol + "&apikey=" + scraper.apiKey
	response, _, err = utils.GetRequest(apiURL)
	if err != nil {
		return
	}

	err = json.Unmarshal(response, &fxRate)
	return
}

func (scraper *TwelvedataScraper) getTwelveStockPrice(symbol string) (stockPrice twelvedataAPIStockResponse, err error) {
	var response []byte

	apiURL := twelvedataApiBaseString + "/price?symbol=" + symbol + "&apikey=" + scraper.apiKey
	response, _, err = utils.GetRequest(apiURL)
	if err != nil {
		return
	}

	err = json.Unmarshal(response, &stockPrice)
	return
}

func (scraper *TwelvedataScraper) getTwelveQuote(symbol string, comm bool) (commodity twelvedataQuoteResponse, err error) {
	var response []byte

	symbols := strings.Split(symbol, DIA_TICKER_SEPARATOR)
	if len(symbols) == 2 {
		symbol = symbols[0] + TWELVEDATA_TICKER_SEPARATOR + symbols[1]
	}

	var apiURL string
	if comm {
		apiURL = twelvedataApiBaseString + "/quote?symbol=" + symbol + "&exchange=commodity" + "&apikey=" + scraper.apiKey
	} else {
		apiURL = twelvedataApiBaseString + "/quote?symbol=" + symbol + "&apikey=" + scraper.apiKey
	}
	response, _, err = utils.GetRequest(apiURL)
	if err != nil {
		return
	}

	err = json.Unmarshal(response, &commodity)
	return
}

func getRwaQuoteFromDia(symbol string, assetType string) (tq TwelvedataQuote, err error) {

	symbols := strings.Split(symbol, TWELVEDATA_TICKER_SEPARATOR)
	if len(symbols) == 2 {
		symbol = symbols[0] + DIA_TICKER_SEPARATOR + symbols[1]
	}

	url := diadataApiBaseString + "rwa/" + assetType + "/" + symbol
	response, _, err := utils.GetRequest(url)
	if err != nil {
		return
	}
	err = json.Unmarshal(response, &tq)

	// Notation in oracle should be USD/GBP instead of USD-GBP
	if (assetType == string(Fiat) || assetType == string(Commodities)) && len(strings.Split(symbol, DIA_TICKER_SEPARATOR)) == 2 {
		tq.Symbol = strings.Split(symbol, DIA_TICKER_SEPARATOR)[0] + TWELVEDATA_TICKER_SEPARATOR + strings.Split(symbol, DIA_TICKER_SEPARATOR)[1]
	}
	return

}

func (scraper *TwelvedataScraper) updateConfig(filePath string) error {
	rwaConfig, err := models.GetRWAConfig(filePath, scraper.branchMarketConfig)
	if err != nil {
		return err
	}

	// Runs concurrently to the poll loop.
	scraper.configMu.Lock()
	scraper.stockSymbols = rwaConfig.Stocks
	scraper.fXTickers = rwaConfig.FX
	scraper.commodities = rwaConfig.Commodities
	scraper.eTFs = rwaConfig.ETF
	scraper.configMu.Unlock()
	scraper.configLoaded.Store(true)

	return nil
}

func (scraper *TwelvedataScraper) DataChannel() chan []byte {
	return scraper.dataChannel
}

func (scraper *TwelvedataScraper) UpdateDoneChannel() chan bool {
	return scraper.updateDoneChannel
}

func (scraper *TwelvedataScraper) Close() error {
	return nil
}

func isMarketTime() (holiday bool, marketTime bool, err error) {
	// New Yorck stock exchange calendar.
	nyse := calendar.XNYS()

	if nyse.IsHoliday(time.Now()) {
		holiday = true
		return
	}

	// Load the America/New_York location (EST/EDT with daylight saving)
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return
	}
	now := time.Now().In(loc)

	openTime := time.Date(now.Year(), now.Month(), now.Day(), 8, 50, 0, 0, loc)
	closeTime := time.Date(now.Year(), now.Month(), now.Day(), 16, 10, 0, 0, loc)

	return false, now.After(openTime) && now.Before(closeTime), nil
}

func getNumSymbols(symbols []string) int {
	l := len(symbols)
	if l == 0 {
		return 0
	}
	if l == 1 && symbols[0] == "" {
		return 0
	}
	return l
}
