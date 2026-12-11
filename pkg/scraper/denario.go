package scraper

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/diadata-org/decentral-data-feeder/pkg/models"
	utils "github.com/diadata-org/decentral-data-feeder/pkg/utils"
	"github.com/tidwall/gjson"
)

const (
	DENARIO_CONFIG_PATH = "denario.json"

	DENARIO_PRICE_FIELD        = "priceAsk"
	DENARIO_PRICE_TIME_FIELD   = "priceDate"
	DENARIO_RESERVE_FIELD      = "amountOunces"
	DENARIO_RESERVE_TIME_FIELD = "date"

	DENARIO_DEFAULT_PRICE_URL   = "https://price.denario.swiss/api"
	DENARIO_DEFAULT_RESERVE_URL = "https://reserve.denario.swiss/api"

	denarioRequestTimeout = 10 * time.Second

	DenarioPrice   dataType = "Price"
	DenarioReserve dataType = "ProofOfReserve"
)

type DenarioQuote struct {
	Key   string    `json:"Key"`
	Value float64   `json:"Value"`
	Time  time.Time `json:"Time"`
	Type  dataType  `json:"Type"`
}

type DenarioScraper struct {
	priceURL           string
	reserveURL         string
	priceAuthKey       string
	reserveAuthKey     string
	httpClient         *http.Client
	assetsMu           sync.RWMutex
	prices             []string
	reserves           []string
	updateTicker       *utils.JitteredTicker
	configUpdateTicker *time.Ticker
	branchMarketConfig string
	maxValueAge        time.Duration
	dataChannel        chan []byte
	updateDoneChannel  chan bool
}

func NewDenarioScraper() *DenarioScraper {

	updateSecs, err := strconv.ParseInt(utils.Getenv("DENARIO_UPDATE_SECONDS", "60"), 10, 64)
	if err != nil {
		log.Errorf("parse DENARIO_UPDATE_SECONDS: %v", err)
		updateSecs = 60
	}
	configUpdateSeconds, err := strconv.Atoi(utils.Getenv("DENARIO_CONFIG_UPDATE_SECONDS", "86400"))
	if err != nil {
		log.Errorf("parse DENARIO_CONFIG_UPDATE_SECONDS: %v", err)
		configUpdateSeconds = 86400
	}
	maxValueAgeSeconds, err := strconv.ParseInt(utils.Getenv("DENARIO_MAX_VALUE_AGE_SECONDS", "0"), 10, 64)
	if err != nil {
		log.Errorf("parse DENARIO_MAX_VALUE_AGE_SECONDS: %v", err)
		maxValueAgeSeconds = 0
	}

	scraper := &DenarioScraper{
		priceURL:           utils.Getenv("DENARIO_PRICE_URL", DENARIO_DEFAULT_PRICE_URL),
		reserveURL:         utils.Getenv("DENARIO_RESERVE_URL", DENARIO_DEFAULT_RESERVE_URL),
		priceAuthKey:       utils.Getenv("DENARIO_AUTH_KEY", ""),
		reserveAuthKey:     utils.Getenv("DENARIO_RESERVE_AUTH_KEY", utils.Getenv("DENARIO_AUTH_KEY", "")),
		httpClient:         &http.Client{Timeout: denarioRequestTimeout},
		updateTicker:       utils.NewPollTicker(time.Duration(updateSecs) * time.Second),
		configUpdateTicker: time.NewTicker(time.Duration(configUpdateSeconds) * time.Second),
		branchMarketConfig: utils.Getenv("DENARIO_BRANCH_MARKET_CONFIG", "add-denario-scraper"),
		maxValueAge:        time.Duration(maxValueAgeSeconds) * time.Second,
	}
	scraper.dataChannel = make(chan []byte)
	scraper.updateDoneChannel = make(chan bool)

	// The scraper runs in one process with other scrapers, so misconfiguration must not exit:
	// a missing token only disables its endpoint, and a failed config load is retried.
	// The price and reserve APIs take different tokens.
	if scraper.priceAuthKey == "" {
		log.Error("DENARIO_AUTH_KEY is not set. Denario prices are disabled.")
	}
	if scraper.reserveAuthKey == "" {
		log.Error("DENARIO_RESERVE_AUTH_KEY is not set. Denario reserves are disabled.")
	}

	err = scraper.updateConfig(DENARIO_CONFIG_PATH)
	if err != nil {
		log.Errorf("Could not load Denario configuration file: %v. Retrying on next update.", err)
	}

	go scraper.mainLoop()
	return scraper
}

func (scraper *DenarioScraper) mainLoop() {

	// Periodically fetch configuration.
	go func() {
		for range scraper.configUpdateTicker.C {
			err := scraper.updateConfig(DENARIO_CONFIG_PATH)
			if err != nil {
				log.Errorf("updateConfig %v", err)
			}
		}
	}()

	// Initial run
	err := scraper.UpdateValues()
	if err != nil {
		log.Error("Denario scraper initial update error: ", err)
	} else {
		scraper.updateDoneChannel <- true
	}

	for range scraper.updateTicker.C {
		err := scraper.UpdateValues()
		if err != nil {
			log.Error("Denario scraper update error: ", err)
			continue
		}
		scraper.updateDoneChannel <- true
	}
}

// UpdateValues fetches all prices and reserves from the configuration file and sends them to the data channel.
// Assets that fail are logged and skipped. Returns an error if no value was sent at all, so that no empty
// oracle update is triggered.
func (scraper *DenarioScraper) UpdateValues() error {

	log.Info("update values for Denario.............")
	prices, reserves := scraper.getAssets()
	if len(prices) == 0 && len(reserves) == 0 {
		// The initial config load failed; don't wait for the config ticker.
		if err := scraper.updateConfig(DENARIO_CONFIG_PATH); err != nil {
			return fmt.Errorf("no Denario configuration loaded: %w", err)
		}
		prices, reserves = scraper.getAssets()
	}

	sent := 0
	if scraper.priceAuthKey != "" {
		sent += scraper.sendValues(scraper.priceURL, scraper.priceAuthKey, prices, DENARIO_PRICE_FIELD, DENARIO_PRICE_TIME_FIELD, DenarioPrice)
	}
	if scraper.reserveAuthKey != "" {
		sent += scraper.sendValues(scraper.reserveURL, scraper.reserveAuthKey, reserves, DENARIO_RESERVE_FIELD, DENARIO_RESERVE_TIME_FIELD, DenarioReserve)
	}
	if sent == 0 {
		return fmt.Errorf("no values for %d prices and %d reserves", len(prices), len(reserves))
	}
	return nil
}

func (scraper *DenarioScraper) sendValues(baseURL, authKey string, assets []string, field, timeField string, t dataType) (sent int) {
	for _, asset := range assets {
		value, valueTime, err := scraper.getValue(baseURL+"/"+asset, authKey, field, timeField)
		if err != nil {
			log.Errorf("get Denario %s for %s: %v", field, asset, err)
			continue
		}
		if age := time.Since(valueTime); scraper.maxValueAge > 0 && !valueTime.IsZero() && age > scraper.maxValueAge {
			log.Warnf("skip %s: %s %v is %v old", asset, timeField, valueTime.Format(time.RFC3339), age.Truncate(time.Second))
			continue
		}

		b, err := json.Marshal(DenarioQuote{Key: asset, Value: value, Time: valueTime, Type: t})
		if err != nil {
			log.Error("marshal Denario data: ", err)
			continue
		}
		scraper.dataChannel <- b
		sent++
	}
	return
}

func (scraper *DenarioScraper) getValue(url, authKey string, field, timeField string) (float64, time.Time, error) {
	var valueTime time.Time

	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, valueTime, err
	}
	req.Header.Set("X-AUTH-TOKEN", authKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := scraper.httpClient.Do(req)
	if err != nil {
		return 0, valueTime, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, valueTime, err
	}
	if resp.StatusCode != http.StatusOK {
		return 0, valueTime, fmt.Errorf("HTTP Response Error %d: %s", resp.StatusCode, body)
	}

	result := gjson.GetBytes(body, field)
	if !result.Exists() {
		return 0, valueTime, fmt.Errorf("no %s in response: %s", field, body)
	}
	if result.Float() <= 0 {
		return 0, valueTime, fmt.Errorf("non-positive %s: %s", field, result.Raw)
	}

	// A missing or unparsable time does not invalidate the value itself.
	if rawTime := gjson.GetBytes(body, timeField); !rawTime.Exists() {
		log.Warnf("no %s in Denario response: %s", timeField, body)
	} else if parsed, errTime := time.Parse(time.RFC3339, rawTime.String()); errTime != nil {
		log.Warnf("parse Denario %s %q: %v", timeField, rawTime.String(), errTime)
	} else {
		valueTime = parsed
	}

	return result.Float(), valueTime, nil
}

func (scraper *DenarioScraper) updateConfig(filePath string) error {

	denarioConfig, err := models.GetDenarioConfig(filePath, scraper.branchMarketConfig)
	if err != nil {
		return err
	}

	// Runs concurrently to UpdateValues.
	scraper.assetsMu.Lock()
	defer scraper.assetsMu.Unlock()
	scraper.prices = denarioConfig.Prices
	scraper.reserves = denarioConfig.Reserves
	return nil
}

func (scraper *DenarioScraper) getAssets() (prices []string, reserves []string) {
	scraper.assetsMu.RLock()
	defer scraper.assetsMu.RUnlock()
	return scraper.prices, scraper.reserves
}

func (scraper *DenarioScraper) DataChannel() chan []byte {
	return scraper.dataChannel
}
func (scraper *DenarioScraper) UpdateDoneChannel() chan bool {
	return scraper.updateDoneChannel
}
func (scraper *DenarioScraper) Close() error {
	return nil
}
