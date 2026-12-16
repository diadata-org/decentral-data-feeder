package scraper

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/diadata-org/decentral-data-feeder/pkg/models"
	utils "github.com/diadata-org/decentral-data-feeder/pkg/utils"
)

const (
	XLSD_URL         = "https://api.diadata.org/xlsd"
	XLSD_CONFIG_PATH = "xlsd.json"
)

type VToken struct {
	Symbol          string          `json:"Token"`
	FairPrice       float64         `json:"FairPrice"`
	CollateralRatio collateralRatio `json:"Collateralratio"`
	BaseAssetSymbol string          `json:"BaseAssetSymbol"`
	BaseAssetPrice  float64         `json:"BaseAssetPrice"`
	Issuer          string          `json:"Issuer"`
	Timestamp       int64           `json:"TimeStamp"`
}

type collateralRatio struct {
	IssuedToken float64 `json:"IssuedToken"`
	LockedToken float64 `json:"LockedToken"`
	Ratio       float64 `json:"Ratio"`
}

type XLSDScraper struct {
	tokens             []string
	configMu           sync.RWMutex
	configLoaded       atomic.Bool
	updateTicker       *utils.JitteredTicker
	configUpdateTicker *time.Ticker
	branchMarketConfig string
	dataChannel        chan []byte
	updateDoneChannel  chan bool
	pairSeparator      string
	dataFreshness      time.Duration
}

func NewXLSDScraper() *XLSDScraper {
	updateSecs, err := strconv.ParseInt(utils.Getenv("XLSD_UPDATE_SECONDS", "30"), 10, 64)
	if err != nil {
		log.Error("Parse XLSD_UPDATE_SECONDS:", err)
		updateSecs = 30
	}
	configUpdateSeconds, err := strconv.Atoi(utils.Getenv("XLSD_CONFIG_UPDATE_SECONDS", "86400"))
	if err != nil {
		log.Errorf("parse XLSD_CONFIG_UPDATE_SECONDS: %v", err)
		configUpdateSeconds = 86400
	}
	dataFreshnessSeconds, err := strconv.Atoi(utils.Getenv("XLSD_DATA_FRESHNESS_SECONDS", "60"))
	if err != nil {
		log.Errorf("parse XLSD_DATA_FRESHNESS_SECONDS: %v", err)
		dataFreshnessSeconds = 60
	}

	scraper := &XLSDScraper{
		updateTicker:       utils.NewPollTicker(time.Duration(updateSecs) * time.Second),
		configUpdateTicker: time.NewTicker(time.Duration(configUpdateSeconds) * time.Second),
		branchMarketConfig: utils.Getenv("XLSD_BRANCH_MARKET_CONFIG", ""),
		pairSeparator:      "/",
		dataFreshness:      time.Duration(dataFreshnessSeconds) * time.Second,
	}
	scraper.dataChannel = make(chan []byte)
	scraper.updateDoneChannel = make(chan bool)

	err = scraper.updateConfig(XLSD_CONFIG_PATH)
	if err != nil {
		// Not fatal: other scrapers run in the same process. Retried on the next poll.
		log.Errorf("Could not load XLSD configuration file: %v. Retrying on next update.", err)
	}

	go scraper.mainLoop()
	return scraper
}

func (scraper *XLSDScraper) mainLoop() {

	// Periodically fetch configuration.
	go func() {
		for range scraper.configUpdateTicker.C {
			err := scraper.updateConfig(XLSD_CONFIG_PATH)
			if err != nil {
				log.Errorf("updateConfig %v", err)
			}
		}
	}()

	// Initial run
	err := scraper.UpdatePrices(XLSD_URL)
	if err != nil {
		log.Error("XLSD scraper initial update error:", err)
	}
	scraper.updateDoneChannel <- true

	for range scraper.updateTicker.C {
		err := scraper.UpdatePrices(XLSD_URL)
		if err != nil {
			log.Error("XLSD scraper update error:", err)
			continue
		}
		scraper.updateDoneChannel <- true
	}
}

func (scraper *XLSDScraper) UpdatePrices(url string) error {

	log.Info("update prices for XLSD.............")
	if !scraper.configLoaded.Load() {
		if err := scraper.updateConfig(XLSD_CONFIG_PATH); err != nil {
			return fmt.Errorf("no XLSD configuration loaded: %w", err)
		}
	}
	allTokens, err := getXLSD(url)
	if err != nil {
		return err
	}
	tokens := scraper.restrictToConfigTokens(allTokens)

	for _, token := range tokens {
		fresh, over := utils.CheckFreshness(time.UnixMilli(token.Timestamp), scraper.dataFreshness)
		if !fresh {
			log.Warnf("token %s timestamp is %v too old", token.Symbol, over)
			continue
		}

		b, err := json.Marshal(token)
		if err != nil {
			log.Error("marshal XLSD data:", err)
			continue
		}
		scraper.dataChannel <- b
	}
	return nil
}

func getXLSD(url string) (resp []VToken, err error) {
	data, _, err := utils.GetRequest(url)
	if err != nil {
		return
	}
	err = json.Unmarshal(data, &resp)

	return
}

func (scraper *XLSDScraper) updateConfig(filePath string) error {

	xlsdConfig, err := models.GetXLSDConfig(filePath, scraper.branchMarketConfig)
	if err != nil {
		return err
	}

	// Runs concurrently to the poll loop.
	scraper.configMu.Lock()
	scraper.tokens = xlsdConfig.Tokens
	scraper.configMu.Unlock()
	scraper.configLoaded.Store(true)
	return nil
}

func (scraper *XLSDScraper) DataChannel() chan []byte {
	return scraper.dataChannel
}
func (scraper *XLSDScraper) UpdateDoneChannel() chan bool {
	return scraper.updateDoneChannel
}
func (scraper *XLSDScraper) Close() error {
	return nil
}

// Restrict all tokens from API response to subset of tokens as given by config file.
func (scraper *XLSDScraper) restrictToConfigTokens(allTokens []VToken) (tokens []VToken) {
	scraper.configMu.RLock()
	configTokens := scraper.tokens
	scraper.configMu.RUnlock()

	for _, token := range allTokens {
		if slices.Contains(configTokens, token.Symbol) {
			tokens = append(tokens, token)
		}
	}
	return
}
