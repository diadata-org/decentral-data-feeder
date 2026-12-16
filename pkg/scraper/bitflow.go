package scraper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/diadata-org/decentral-data-feeder/pkg/models"
	utils "github.com/diadata-org/decentral-data-feeder/pkg/utils"
	metacontract "github.com/diadata-org/lumina-library/contracts/lumina/metacontract"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

const (
	BITFLOW_CONFIG_PATH = "bitflow.json"

	bitflowDefaultBaseMetacontract = "0xBd82Fc0067CA5977b86c6EDB579f90DFcFb62D7d"

	// The bin price returned by the API is scaled by 1e8 and not adjusted for
	// the tokens' decimals.
	bitflowBinPriceScale = 1e8

	bitflowPoolStatusActive = "active"
	bitflowMaxResponseBytes = 8 << 20
)

var errBitflowNoValues = errors.New("no values sent")

type BitflowQuote struct {
	Key    string    `json:"Key"`    // e.g. "sBTC/USD"
	Value  float64   `json:"Value"`  // USD
	Time   time.Time `json:"Time"`   // poll time; only set when Height advanced
	Height int64     `json:"Height"` // Bitflow state_height, for logs
	Pools  int       `json:"Pools"`  // pools in the median, for logs
}

type bitflowBaseReader interface {
	GetValue(ctx context.Context, key string) (value *big.Int, timestamp *big.Int, err error)
}

type bitflowStatus struct {
	Ready       bool  `json:"ready"`
	ChainTip    int64 `json:"chain_tip"`
	StateHeight int64 `json:"state_height"`
	TipLag      int64 `json:"tip_lag"`
}

type bitflowPoolRecord struct {
	PoolID     string `json:"pool_id"`
	AmmType    string `json:"amm_type"`
	Quotable   bool   `json:"quotable"`
	PoolStatus string `json:"pool_status"`
	ReserveX   string `json:"reserve_x"`
	ReserveY   string `json:"reserve_y"`
}

type bitflowPoolsResponse struct {
	Pools []bitflowPoolRecord `json:"pools"`
}

type bitflowBin struct {
	BinID    int64  `json:"bin_id"`
	ReserveX string `json:"reserve_x"`
	ReserveY string `json:"reserve_y"`
	Price    string `json:"price"`
}

type bitflowBinsResponse struct {
	Success     bool         `json:"success"`
	PoolID      string       `json:"pool_id"`
	ActiveBinID *int64       `json:"active_bin_id"`
	Bins        []bitflowBin `json:"bins"`
}

type hiroInfo struct {
	StacksTipHeight int64 `json:"stacks_tip_height"`
}

type BitflowScraper struct {
	apiURL          string
	apiKey          string
	hiroURL         string
	httpClient      *http.Client
	maxTipLag       int64
	maxTipLagVsHiro int64
	hiroCheckEvery  int64
	basePrecision   int

	basesMu     sync.Mutex
	bases       bitflowBaseReader
	baseAddress common.Address

	configMu sync.RWMutex
	config   models.BitflowConfig

	pollCount  int64
	lastHeight map[string]int64
	windows    map[string][]bitflowSample

	now                func() time.Time
	updateTicker       *utils.JitteredTicker
	configUpdateTicker *time.Ticker
	branchMarketConfig string
	dataChannel        chan []byte
	updateDoneChannel  chan bool
}

func NewBitflowScraper() *BitflowScraper {

	updateSecs := bitflowEnvInt("BITFLOW_UPDATE_SECONDS", 60, 1)
	configUpdateSeconds := bitflowEnvInt("BITFLOW_CONFIG_UPDATE_SECONDS", 86400, 1)
	httpTimeoutSeconds := bitflowEnvInt("BITFLOW_HTTP_TIMEOUT_SECONDS", 10, 1)

	scraper := &BitflowScraper{
		apiURL:             strings.TrimRight(utils.Getenv("BITFLOW_API_URL", "https://bff.bitflowapis.finance/api"), "/"),
		apiKey:             utils.Getenv("BITFLOW_API_KEY", ""),
		hiroURL:            strings.TrimRight(utils.Getenv("BITFLOW_HIRO_URL", "https://api.hiro.so"), "/"),
		httpClient:         &http.Client{Timeout: time.Duration(httpTimeoutSeconds) * time.Second},
		maxTipLag:          bitflowEnvInt("BITFLOW_MAX_TIP_LAG", 2, 0),
		maxTipLagVsHiro:    bitflowEnvInt("BITFLOW_MAX_TIP_LAG_VS_HIRO", 3, 0),
		hiroCheckEvery:     bitflowEnvInt("BITFLOW_HIRO_CHECK_EVERY", 1, 1),
		basePrecision:      int(bitflowEnvInt("BITFLOW_BASE_METACONTRACT_PRECISION", 18, 0)),
		baseAddress:        common.HexToAddress(utils.Getenv("BITFLOW_BASE_METACONTRACT_ADDRESS", bitflowDefaultBaseMetacontract)),
		lastHeight:         make(map[string]int64),
		now:                time.Now,
		updateTicker:       utils.NewPollTicker(time.Duration(updateSecs) * time.Second),
		configUpdateTicker: time.NewTicker(time.Duration(configUpdateSeconds) * time.Second),
		branchMarketConfig: utils.Getenv("BITFLOW_BRANCH_MARKET_CONFIG", ""),
	}
	scraper.dataChannel = make(chan []byte)
	scraper.updateDoneChannel = make(chan bool)

	err := scraper.updateConfig(BITFLOW_CONFIG_PATH)
	if err != nil {
		log.Fatal("Could not load Bitflow configuration file: ", err)
	}

	go scraper.mainLoop()
	return scraper
}

func bitflowEnvInt(name string, fallback int64, min int64) int64 {
	value, err := strconv.ParseInt(utils.Getenv(name, strconv.FormatInt(fallback, 10)), 10, 64)
	if err != nil {
		log.Errorf("parse %s: %v", name, err)
		return fallback
	}
	if value < min {
		log.Errorf("%s = %d is below %d; using %d", name, value, min, fallback)
		return fallback
	}
	return value
}

func (scraper *BitflowScraper) mainLoop() {

	// Periodically fetch configuration.
	go func() {
		for range scraper.configUpdateTicker.C {
			err := scraper.updateConfig(BITFLOW_CONFIG_PATH)
			if err != nil {
				log.Errorf("Bitflow updateConfig: %v", err)
			}
		}
	}()

	scraper.poll()
	for range scraper.updateTicker.C {
		scraper.poll()
	}
}

func (scraper *BitflowScraper) poll() {
	err := scraper.UpdateValues()
	if err != nil {
		log.Warn("Bitflow scraper update: ", err)
		return
	}
	scraper.updateDoneChannel <- true
}

func (scraper *BitflowScraper) UpdateValues() error {

	log.Info("update values for Bitflow.............")
	ctx := context.Background()
	config := scraper.getConfig()
	now := scraper.now()
	scraper.pollCount++

	var status bitflowStatus
	if err := scraper.getJSON(scraper.apiURL+"/quotes/v2/status", true, &status); err != nil {
		return fmt.Errorf("%w: status: %v", errBitflowNoValues, err)
	}
	if !status.Ready || status.StateHeight <= 0 || status.ChainTip <= 0 {
		return fmt.Errorf("%w: gate status: ready %v, state_height %d, chain_tip %d", errBitflowNoValues, status.Ready, status.StateHeight, status.ChainTip)
	}
	if status.TipLag < 0 || status.TipLag > scraper.maxTipLag {
		return fmt.Errorf("%w: gate tip lag: %d exceeds %d", errBitflowNoValues, status.TipLag, scraper.maxTipLag)
	}

	// Bitflow's tip_lag is its own view. Compare against an independent node,
	// as a stuck Bitflow node could report a lag of 0.
	if (scraper.pollCount-1)%scraper.hiroCheckEvery == 0 {
		var hiro hiroInfo
		if err := scraper.getJSON(scraper.hiroURL+"/v2/info", false, &hiro); err != nil {
			return fmt.Errorf("%w: gate hiro: %v", errBitflowNoValues, err)
		}
		if hiro.StacksTipHeight <= 0 {
			return fmt.Errorf("%w: gate hiro: no stacks_tip_height", errBitflowNoValues)
		}
		if lag := hiro.StacksTipHeight - status.ChainTip; lag > scraper.maxTipLagVsHiro {
			return fmt.Errorf("%w: gate hiro: Bitflow tip %d trails Hiro tip %d by %d", errBitflowNoValues, status.ChainTip, hiro.StacksTipHeight, lag)
		}
	}

	var poolsResponse bitflowPoolsResponse
	if err := scraper.getJSON(scraper.apiURL+"/quotes/v2/pools", true, &poolsResponse); err != nil {
		return fmt.Errorf("%w: pools: %v", errBitflowNoValues, err)
	}
	poll := &bitflowPoll{
		scraper: scraper,
		ctx:     ctx,
		config:  config,
		now:     now,
		pools:   make(map[string]bitflowPoolRecord, len(poolsResponse.Pools)),
		bases:   make(map[string]bitflowBaseResult),
		bins:    make(map[string]bitflowBinsResult),
	}
	for _, record := range poolsResponse.Pools {
		poll.pools[record.PoolID] = record
	}

	sent := 0
	for _, group := range config.Groups {
		// A value is only a new observation at a new height. Re-sending at an
		// old height would make a frozen price look fresh downstream.
		if status.StateHeight <= scraper.lastHeight[group.Key] {
			log.Infof("Bitflow %s: state_height %d not newer than last sent %d", group.Key, status.StateHeight, scraper.lastHeight[group.Key])
			continue
		}

		value, pools, ok := poll.priceGroup(group)
		if !ok {
			continue
		}
		if group.WindowSeconds > 0 {
			value, ok = scraper.windowMedian(group, value, status.StateHeight, now)
			if !ok {
				continue
			}
		}

		b, err := json.Marshal(BitflowQuote{Key: group.Key, Value: value, Time: now, Height: status.StateHeight, Pools: pools})
		if err != nil {
			log.Error("marshal Bitflow data: ", err)
			continue
		}
		scraper.dataChannel <- b
		scraper.lastHeight[group.Key] = status.StateHeight
		sent++
	}

	if sent == 0 {
		return fmt.Errorf("%w for %d groups at state_height %d", errBitflowNoValues, len(config.Groups), status.StateHeight)
	}
	return nil
}

type bitflowSample struct {
	time   time.Time
	height int64
	value  float64
}

// windowMedian records @value and returns the median of the group's window.
// Nothing is published until the window spans half its length, so a restart
// or a gated stretch cannot publish an unsmoothed value.
func (scraper *BitflowScraper) windowMedian(group models.BitflowGroup, value float64, height int64, now time.Time) (float64, bool) {
	if scraper.windows == nil {
		scraper.windows = make(map[string][]bitflowSample)
	}
	window := time.Duration(group.WindowSeconds) * time.Second
	samples := scraper.windows[group.Key]
	for len(samples) > 0 && now.Sub(samples[0].time) > window {
		samples = samples[1:]
	}
	if len(samples) == 0 || samples[len(samples)-1].height < height {
		samples = append(samples, bitflowSample{time: now, height: height, value: value})
	}
	scraper.windows[group.Key] = samples

	if span := now.Sub(samples[0].time); span < window/2 {
		log.Infof("Bitflow %s: window holds %d values over %v, need %v", group.Key, len(samples), span.Truncate(time.Second), window/2)
		return 0, false
	}
	values := make([]float64, len(samples))
	for i, sample := range samples {
		values[i] = sample.value
	}
	return median(values), true
}

type bitflowBaseResult struct {
	price float64
	err   error
}

type bitflowBinsResult struct {
	bins bitflowBinsResponse
	err  error
}

type bitflowPoll struct {
	scraper *BitflowScraper
	ctx     context.Context
	config  models.BitflowConfig
	now     time.Time
	pools   map[string]bitflowPoolRecord
	bases   map[string]bitflowBaseResult
	bins    map[string]bitflowBinsResult
}

func (poll *bitflowPoll) priceGroup(group models.BitflowGroup) (value float64, pools int, ok bool) {

	usdPrices := make([]float64, 0, len(group.Pools))
	for _, pool := range group.Pools {
		usd, err := poll.pricePool(pool)
		if err != nil {
			log.Warnf("Bitflow %s: drop pool %s: %v", group.Key, pool.PoolID, err)
			continue
		}
		usdPrices = append(usdPrices, usd)
	}

	if len(usdPrices) < group.MinPools {
		log.Warnf("Bitflow %s: gate MinPools: %d of %d pools qualify, need %d", group.Key, len(usdPrices), len(group.Pools), group.MinPools)
		return 0, 0, false
	}
	value = median(usdPrices)

	if group.Method == models.BitflowMethodPeg {
		// A peg group publishes the peg itself. The pools only decide whether
		// it is published, so thin pools can stop the key but never move it.
		peg, err := poll.basePrice(group.PegBase)
		if err != nil {
			log.Warnf("Bitflow %s: gate peg base: %v", group.Key, err)
			return 0, 0, false
		}
		if deviation := math.Abs(value/peg - 1); deviation > group.PegBand {
			log.Warnf("Bitflow %s: gate peg band: median %v of %d pools is %.4f from peg %v, band %v", group.Key, value, len(usdPrices), deviation, peg, group.PegBand)
			return 0, 0, false
		}
		value = peg
	}

	if value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		log.Errorf("Bitflow %s: invalid value %v", group.Key, value)
		return 0, 0, false
	}
	return value, len(usdPrices), true
}

func (poll *bitflowPoll) pricePool(pool models.BitflowPool) (float64, error) {

	record, ok := poll.pools[pool.PoolID]
	if !ok {
		return 0, errors.New("gate pool status: not listed by the API")
	}
	if record.PoolStatus != bitflowPoolStatusActive || !record.Quotable {
		return 0, fmt.Errorf("gate pool status: pool_status %q, quotable %v", record.PoolStatus, record.Quotable)
	}
	if record.AmmType != pool.Kind {
		return 0, fmt.Errorf("gate pool status: amm_type %q, configured as %q", record.AmmType, pool.Kind)
	}

	base, err := poll.basePrice(pool.Base)
	if err != nil {
		return 0, fmt.Errorf("gate base price: %w", err)
	}

	var mid, bidY, askY float64
	switch pool.Kind {
	case models.BitflowKindDLMM:
		bins, errBins := poll.getBins(pool.PoolID)
		if errBins != nil {
			return 0, fmt.Errorf("bins: %w", errBins)
		}
		mid, bidY, askY, err = dlmmMidDepth(bins, pool)
	case models.BitflowKindXYK, models.BitflowKindVelar, models.BitflowKindAlex:
		// ALEX pools are constant product only at factor 1e8, which the API
		// does not report. Check it on chain before pinning one.
		mid, bidY, askY, err = cpmmMidDepth(record, pool)
	default:
		return 0, fmt.Errorf("unsupported kind %q", pool.Kind)
	}
	if err != nil {
		return 0, err
	}

	// The mid is Y per X. When X is priced, Y is the base. When Y is priced, X
	// is the base and Y costs base / mid.
	yUSD := base
	priced := mid
	if pool.PricedIs == models.BitflowPricedY {
		yUSD = base / mid
		priced = 1 / mid
	}
	if bidUSD, askUSD := bidY*yUSD, askY*yUSD; bidUSD < pool.MinDepthUSD || askUSD < pool.MinDepthUSD {
		return 0, fmt.Errorf("gate depth: bid $%.0f, ask $%.0f within %v of mid, need $%.0f", bidUSD, askUSD, pool.DepthBand, pool.MinDepthUSD)
	}

	usd := priced * base
	if usd <= 0 || math.IsNaN(usd) || math.IsInf(usd, 0) {
		return 0, fmt.Errorf("invalid price %v", usd)
	}
	return usd, nil
}

func (poll *bitflowPoll) basePrice(name string) (float64, error) {
	if result, ok := poll.bases[name]; ok {
		return result.price, result.err
	}
	price, err := poll.readBasePrice(name)
	poll.bases[name] = bitflowBaseResult{price: price, err: err}
	return price, err
}

func (poll *bitflowPoll) readBasePrice(name string) (float64, error) {
	base, ok := poll.config.Bases[name]
	if !ok {
		return 0, fmt.Errorf("unknown base %q", name)
	}
	reader, err := poll.scraper.baseReader()
	if err != nil {
		return 0, fmt.Errorf("%s: %w", base.Key, err)
	}
	value, timestamp, err := reader.GetValue(poll.ctx, base.Key)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", base.Key, err)
	}
	if value == nil || value.Sign() <= 0 {
		return 0, fmt.Errorf("%s: non-positive value %v", base.Key, value)
	}
	if timestamp == nil || timestamp.Sign() <= 0 || !timestamp.IsInt64() {
		return 0, fmt.Errorf("%s: no timestamp", base.Key)
	}
	if age := poll.now.Sub(time.Unix(timestamp.Int64(), 0)); age > time.Duration(base.MaxAgeSeconds)*time.Second {
		return 0, fmt.Errorf("%s: value is %v old, limit %ds", base.Key, age.Truncate(time.Second), base.MaxAgeSeconds)
	}

	scale := new(big.Float).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(poll.scraper.basePrecision)), nil))
	price, _ := new(big.Float).Quo(new(big.Float).SetInt(value), scale).Float64()
	if price <= 0 || math.IsInf(price, 0) {
		return 0, fmt.Errorf("%s: invalid price %v", base.Key, price)
	}
	return price, nil
}

func (poll *bitflowPoll) getBins(poolID string) (bitflowBinsResponse, error) {
	if result, ok := poll.bins[poolID]; ok {
		return result.bins, result.err
	}
	var bins bitflowBinsResponse
	err := poll.scraper.getJSON(poll.scraper.apiURL+"/quotes/v2/bins/"+url.PathEscape(poolID), true, &bins)
	if err == nil && (!bins.Success || bins.PoolID != poolID) {
		err = fmt.Errorf("unexpected response: success %v, pool_id %q", bins.Success, bins.PoolID)
	}
	poll.bins[poolID] = bitflowBinsResult{bins: bins, err: err}
	return bins, err
}

func dlmmMidDepth(bins bitflowBinsResponse, pool models.BitflowPool) (mid, bidY, askY float64, err error) {
	if bins.ActiveBinID == nil {
		return 0, 0, 0, errors.New("no active bin")
	}
	scaleX := math.Pow10(pool.DecimalsX)
	scaleY := math.Pow10(pool.DecimalsY)
	priceScale := math.Pow10(pool.DecimalsX-pool.DecimalsY) / bitflowBinPriceScale

	for _, bin := range bins.Bins {
		if bin.BinID != *bins.ActiveBinID {
			continue
		}
		raw, errParse := parseBitflowAmount(bin.Price)
		if errParse != nil {
			return 0, 0, 0, fmt.Errorf("active bin price: %w", errParse)
		}
		mid = raw * priceScale
		break
	}
	if mid <= 0 {
		return 0, 0, 0, fmt.Errorf("active bin %d has no price", *bins.ActiveBinID)
	}

	lower := mid * (1 - pool.DepthBand)
	upper := mid * (1 + pool.DepthBand)
	for _, bin := range bins.Bins {
		raw, errParse := parseBitflowAmount(bin.Price)
		if errParse != nil {
			return 0, 0, 0, fmt.Errorf("bin %d price: %w", bin.BinID, errParse)
		}
		price := raw * priceScale
		if price < lower || price > upper {
			continue
		}
		reserveX, errParse := parseBitflowAmount(bin.ReserveX)
		if errParse != nil {
			return 0, 0, 0, fmt.Errorf("bin %d reserve_x: %w", bin.BinID, errParse)
		}
		reserveY, errParse := parseBitflowAmount(bin.ReserveY)
		if errParse != nil {
			return 0, 0, 0, fmt.Errorf("bin %d reserve_y: %w", bin.BinID, errParse)
		}
		if price <= mid {
			bidY += reserveY / scaleY
		}
		if price >= mid {
			askY += reserveX / scaleX * price
		}
	}
	return mid, bidY, askY, nil
}

func cpmmMidDepth(record bitflowPoolRecord, pool models.BitflowPool) (mid, bidY, askY float64, err error) {
	reserveX, err := parseBitflowAmount(record.ReserveX)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("reserve_x: %w", err)
	}
	reserveY, err := parseBitflowAmount(record.ReserveY)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("reserve_y: %w", err)
	}
	x := reserveX / math.Pow10(pool.DecimalsX)
	y := reserveY / math.Pow10(pool.DecimalsY)
	if x <= 0 || y <= 0 {
		return 0, 0, 0, errors.New("empty reserves")
	}
	mid = y / x
	bidY = pool.DepthBand / 2 * y
	askY = pool.DepthBand / 2 * x * mid
	return mid, bidY, askY, nil
}

func parseBitflowAmount(s string) (float64, error) {
	value, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return 0, fmt.Errorf("not an integer: %q", s)
	}
	if value.Sign() < 0 {
		return 0, fmt.Errorf("negative amount: %q", s)
	}
	f, _ := new(big.Float).SetInt(value).Float64()
	if math.IsInf(f, 0) {
		return 0, fmt.Errorf("amount out of range: %q", s)
	}
	return f, nil
}

func median(values []float64) float64 {
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func (scraper *BitflowScraper) getJSON(requestURL string, withAPIKey bool, target interface{}) error {
	req, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if withAPIKey && scraper.apiKey != "" {
		req.Header.Set("X-API-Key", scraper.apiKey)
	}

	resp, err := scraper.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, bitflowMaxResponseBytes))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		if len(body) > 200 {
			body = body[:200]
		}
		return fmt.Errorf("HTTP Response Error %d: %s", resp.StatusCode, body)
	}
	if err = json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

func (scraper *BitflowScraper) baseReader() (bitflowBaseReader, error) {
	scraper.basesMu.Lock()
	defer scraper.basesMu.Unlock()
	if scraper.bases != nil {
		return scraper.bases, nil
	}

	client, err := utils.MakeEthClient(utils.Getenv("BLOCKCHAIN_NODE", ""), utils.Getenv("BACKUP_NODE", ""))
	if err != nil {
		return nil, fmt.Errorf("connect to node: %w", err)
	}
	reader, err := newMetacontractBaseReader(scraper.baseAddress, client)
	if err != nil {
		client.Close()
		return nil, err
	}
	scraper.bases = reader
	return reader, nil
}

type metacontractBaseReader struct {
	caller *metacontract.LuminametacontractCaller
}

func newMetacontractBaseReader(address common.Address, client *ethclient.Client) (*metacontractBaseReader, error) {
	caller, err := metacontract.NewLuminametacontractCaller(address, client)
	if err != nil {
		return nil, fmt.Errorf("bind metacontract %s: %w", address.Hex(), err)
	}
	return &metacontractBaseReader{caller: caller}, nil
}

func (reader *metacontractBaseReader) GetValue(ctx context.Context, key string) (*big.Int, *big.Int, error) {
	return reader.caller.GetValue(&bind.CallOpts{Context: ctx}, key)
}

func (scraper *BitflowScraper) updateConfig(filePath string) error {

	config, err := models.GetBitflowConfig(filePath, scraper.branchMarketConfig)
	if err != nil {
		return err
	}

	scraper.configMu.Lock()
	defer scraper.configMu.Unlock()
	scraper.config = config
	return nil
}

func (scraper *BitflowScraper) getConfig() models.BitflowConfig {
	scraper.configMu.RLock()
	defer scraper.configMu.RUnlock()
	return scraper.config
}

func (scraper *BitflowScraper) DataChannel() chan []byte {
	return scraper.dataChannel
}
func (scraper *BitflowScraper) UpdateDoneChannel() chan bool {
	return scraper.updateDoneChannel
}
func (scraper *BitflowScraper) Close() error {
	return nil
}
