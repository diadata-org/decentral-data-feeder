package scraper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diadata-org/decentral-data-feeder/pkg/models"
)

// Fixtures in testdata/bitflow were recorded from the live API on 2026-12-11
// at state_height 9694559. Bins further than 6% from the active bin were
// dropped; that does not change any depth within a 2% band.
const (
	bitflowDeployer = "SM1FKXGNZJWSTWDWXQZJNF7B5TV5ZB235JTCXYXKD."

	poolSbtcUsdcxV3 = bitflowDeployer + "dlmm-pool-sbtc-usdcx-v-3-bps-10"
	poolSbtcUsdcxV1 = bitflowDeployer + "dlmm-pool-sbtc-usdcx-v-1-bps-10"
	poolSbtcUsdcxV2 = bitflowDeployer + "dlmm-pool-sbtc-usdcx-v-2-bps-10"
	poolStxSbtc     = bitflowDeployer + "dlmm-pool-stx-sbtc-v-1-bps-15"
	poolStstxStx    = bitflowDeployer + "dlmm-pool-ststx-stx-v-1-bps-1"
	poolStxUsdcx    = bitflowDeployer + "dlmm-pool-stx-usdcx-v-1-bps-10"

	// Mids of the recorded active bins, as Y per X.
	fixtureMidSbtcUsdcxV3 = 46654.616217
	fixtureMidStxSbtc     = 4.2428e-06
	fixtureMidStstxStx    = 1.19551793
	fixtureMidStxUsdcx    = 0.19983147

	fixtureHeight = 9694559

	testSTX  = 0.2
	testBTC  = 46650.0
	testUSDC = 0.9998
)

var bitflowTestNow = time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

type fakeResponse struct {
	code int
	body string
}

// fakeBitflowAPI serves Bitflow under /api and Hiro under /v2, from state that
// a test can change between polls.
type fakeBitflowAPI struct {
	mu        sync.Mutex
	status    bitflowStatus
	hiroTip   int64
	pools     map[string]bitflowPoolRecord
	bins      map[string]string
	overrides map[string]fakeResponse
	delay     time.Duration
	apiKeys   map[string]string
	server    *httptest.Server
}

func newFakeBitflowAPI(t *testing.T) *fakeBitflowAPI {
	t.Helper()
	api := &fakeBitflowAPI{
		status:    bitflowStatus{Ready: true, ChainTip: 100, StateHeight: 100},
		hiroTip:   100,
		pools:     make(map[string]bitflowPoolRecord),
		bins:      make(map[string]string),
		overrides: make(map[string]fakeResponse),
		apiKeys:   make(map[string]string),
	}
	api.server = httptest.NewServer(http.HandlerFunc(api.serve))
	t.Cleanup(api.server.Close)
	return api
}

func (api *fakeBitflowAPI) serve(w http.ResponseWriter, r *http.Request) {
	api.mu.Lock()
	defer api.mu.Unlock()
	time.Sleep(api.delay)
	api.apiKeys[r.URL.Path] = r.Header.Get("X-API-Key")

	if override, ok := api.overrides[r.URL.Path]; ok {
		w.WriteHeader(override.code)
		_, _ = w.Write([]byte(override.body))
		return
	}

	const binsPath = "/api/quotes/v2/bins/"
	switch {
	case r.URL.Path == "/api/quotes/v2/status":
		_ = json.NewEncoder(w).Encode(api.status)
	case r.URL.Path == "/api/quotes/v2/pools":
		response := bitflowPoolsResponse{}
		for _, record := range api.pools {
			response.Pools = append(response.Pools, record)
		}
		_ = json.NewEncoder(w).Encode(response)
	case strings.HasPrefix(r.URL.Path, binsPath):
		body, ok := api.bins[strings.TrimPrefix(r.URL.Path, binsPath)]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(body))
	case r.URL.Path == "/v2/info":
		_ = json.NewEncoder(w).Encode(hiroInfo{StacksTipHeight: api.hiroTip})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (api *fakeBitflowAPI) set(change func()) {
	api.mu.Lock()
	defer api.mu.Unlock()
	change()
}

// addPool adds an active HODLMM pool with a single bin at @mid (Y per X)
// holding @unitsX and @unitsY whole tokens.
func (api *fakeBitflowAPI) addPool(pool models.BitflowPool, mid, unitsX, unitsY float64) {
	price := math.Round(mid * bitflowBinPriceScale / math.Pow10(pool.DecimalsX-pool.DecimalsY))
	reserveX := fmt.Sprintf("%.0f", unitsX*math.Pow10(pool.DecimalsX))
	reserveY := fmt.Sprintf("%.0f", unitsY*math.Pow10(pool.DecimalsY))
	api.set(func() {
		api.pools[pool.PoolID] = bitflowPoolRecord{
			PoolID: pool.PoolID, AmmType: pool.Kind, Quotable: true, PoolStatus: "active",
			ReserveX: reserveX, ReserveY: reserveY,
		}
		api.bins[pool.PoolID] = fmt.Sprintf(
			`{"success":true,"pool_id":%q,"total_bins":1,"active_bin_id":7,"error":null,"bins":[{"bin_id":7,"reserve_x":%q,"reserve_y":%q,"price":"%.0f"}]}`,
			pool.PoolID, reserveX, reserveY, price)
	})
}

func readBitflowFixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "bitflow", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return raw
}

// newFixtureBitflowAPI serves the recorded responses.
func newFixtureBitflowAPI(t *testing.T) *fakeBitflowAPI {
	t.Helper()
	api := newFakeBitflowAPI(t)

	if err := json.Unmarshal(readBitflowFixture(t, "status.json"), &api.status); err != nil {
		t.Fatalf("decode status fixture: %v", err)
	}
	var hiro hiroInfo
	if err := json.Unmarshal(readBitflowFixture(t, "hiro_info.json"), &hiro); err != nil {
		t.Fatalf("decode hiro fixture: %v", err)
	}
	api.hiroTip = hiro.StacksTipHeight

	var pools bitflowPoolsResponse
	if err := json.Unmarshal(readBitflowFixture(t, "pools.json"), &pools); err != nil {
		t.Fatalf("decode pools fixture: %v", err)
	}
	for _, record := range pools.Pools {
		api.pools[record.PoolID] = record
	}
	for _, poolID := range []string{poolSbtcUsdcxV3, poolSbtcUsdcxV1, poolSbtcUsdcxV2, poolStxSbtc, poolStstxStx, poolStxUsdcx} {
		name := "bins_" + strings.TrimPrefix(poolID, bitflowDeployer+"dlmm-pool-") + ".json"
		api.bins[poolID] = string(readBitflowFixture(t, name))
	}
	return api
}

func fixtureBins(t *testing.T, poolID string) bitflowBinsResponse {
	t.Helper()
	var bins bitflowBinsResponse
	name := "bins_" + strings.TrimPrefix(poolID, bitflowDeployer+"dlmm-pool-") + ".json"
	if err := json.Unmarshal(readBitflowFixture(t, name), &bins); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	return bins
}

type fakeBaseValue struct {
	value     *big.Int
	timestamp *big.Int
	err       error
}

// fakeBases stands in for the crypto metacontract.
type fakeBases map[string]fakeBaseValue

func (bases fakeBases) GetValue(_ context.Context, key string) (*big.Int, *big.Int, error) {
	base, ok := bases[key]
	if !ok {
		return nil, nil, errors.New("execution reverted")
	}
	return base.value, base.timestamp, base.err
}

// freshBase is a base price with 18 decimals, written 10 seconds before the
// test's poll time.
func freshBase(price float64) fakeBaseValue {
	scaled, _ := new(big.Float).Mul(big.NewFloat(price), big.NewFloat(1e18)).Int(nil)
	return fakeBaseValue{value: scaled, timestamp: big.NewInt(bitflowTestNow.Unix() - 10)}
}

func defaultBases() fakeBases {
	return fakeBases{"STX/USD": freshBase(testSTX), "BTC/USD": freshBase(testBTC), "USDC/USD": freshBase(testUSDC)}
}

// onlyHost fails any request that does not go to the fake API. The source must
// never fall back to another price API.
type onlyHost struct {
	t    *testing.T
	host string
	next http.RoundTripper
}

func (transport onlyHost) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != transport.host {
		transport.t.Errorf("request to unexpected host: %s", r.URL)
		return nil, fmt.Errorf("unexpected host %s", r.URL.Host)
	}
	return transport.next.RoundTrip(r)
}

// Builds a scraper against @api without starting its loops. The data channel
// is buffered, so UpdateValues does not block without an updater.
func testBitflowScraper(t *testing.T, api *fakeBitflowAPI, config models.BitflowConfig, bases bitflowBaseReader) *BitflowScraper {
	t.Helper()
	if err := config.Validate(); err != nil {
		t.Fatalf("test config: %v", err)
	}
	host := strings.TrimPrefix(api.server.URL, "http://")
	return &BitflowScraper{
		apiURL:          api.server.URL + "/api",
		hiroURL:         api.server.URL,
		httpClient:      &http.Client{Timeout: 5 * time.Second, Transport: onlyHost{t: t, host: host, next: http.DefaultTransport}},
		maxTipLag:       2,
		maxTipLagVsHiro: 3,
		hiroCheckEvery:  1,
		basePrecision:   18,
		bases:           bases,
		config:          config,
		lastHeight:      make(map[string]int64),
		now:             func() time.Time { return bitflowTestNow },
		dataChannel:     make(chan []byte, len(config.Groups)),
	}
}

func sentBitflowQuotes(t *testing.T, scraper *BitflowScraper) map[string]BitflowQuote {
	t.Helper()
	quotes := make(map[string]BitflowQuote)
	for len(scraper.dataChannel) > 0 {
		var quote BitflowQuote
		if err := json.Unmarshal(<-scraper.dataChannel, &quote); err != nil {
			t.Fatalf("unmarshal quote: %v", err)
		}
		quotes[quote.Key] = quote
	}
	return quotes
}

func readBitflowConfigFile(t *testing.T) models.BitflowConfig {
	t.Helper()
	return readBitflowConfigAt(t, "../../config/rwa/bitflow.json")
}

// The shipped configuration plus the USDCx/USD peg group, which is out of the
// first release's scope but stays covered against the recorded API state.
func readBitflowConfigWithUSDCx(t *testing.T) models.BitflowConfig {
	t.Helper()
	return readBitflowConfigAt(t, "testdata/bitflow/config_with_usdcx.json")
}

func readBitflowConfigAt(t *testing.T, path string) models.BitflowConfig {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}

	// A misspelled field would silently change a gate.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var strict models.BitflowConfig
	if err := decoder.Decode(&strict); err != nil {
		t.Fatalf("decode bitflow.json: %v", err)
	}

	config, err := models.ParseBitflowConfig(raw)
	if err != nil {
		t.Fatalf("parse bitflow.json: %v", err)
	}
	return config
}

func near(got, want float64) bool {
	return math.Abs(got-want) <= 1e-9*math.Abs(want)
}

func assertNoValues(t *testing.T, scraper *BitflowScraper, err error) {
	t.Helper()
	if !errors.Is(err, errBitflowNoValues) {
		t.Fatalf("UpdateValues error = %v, want errBitflowNoValues", err)
	}
	if quotes := sentBitflowQuotes(t, scraper); len(quotes) != 0 {
		t.Fatalf("sent %v, want nothing", quotes)
	}
}

// A synthetic pool that prices its X token in USDC, with 8 and 6 decimals like
// sBTC/USDCx.
func usdcPool(name string) models.BitflowPool {
	return models.BitflowPool{
		PoolID: "SP000." + name, Kind: models.BitflowKindDLMM, PricedIs: models.BitflowPricedX,
		DecimalsX: 8, DecimalsY: 6, Base: "USDC", DepthBand: 0.02, MinDepthUSD: 3000,
	}
}

// A synthetic STX/USDCx pool used as a leg that prices USDCx (its Y token).
func usdcxLeg(name string) models.BitflowPool {
	return models.BitflowPool{
		PoolID: "SP000." + name, Kind: models.BitflowKindDLMM, PricedIs: models.BitflowPricedY,
		DecimalsX: 6, DecimalsY: 6, Base: "STX", DepthBand: 0.02, MinDepthUSD: 1000,
	}
}

func testBases() map[string]models.BitflowBase {
	return map[string]models.BitflowBase{
		"STX":  {Key: "STX/USD", MaxAgeSeconds: 900},
		"BTC":  {Key: "BTC/USD", MaxAgeSeconds: 900},
		"USDC": {Key: "USDC/USD", MaxAgeSeconds: 3600},
	}
}

func medianGroup(key string, minPools int, pools ...models.BitflowPool) models.BitflowGroup {
	return models.BitflowGroup{Key: key, Method: models.BitflowMethodMedian, MinPools: minPools, Pools: pools}
}

func TestBitflowConfigFile(t *testing.T) {
	config := readBitflowConfigFile(t)

	keys := make([]string, 0, len(config.Groups))
	for _, group := range config.Groups {
		keys = append(keys, group.Key+":"+group.Method)
	}
	want := "sBTC/USD:median,stSTX/USD:median,WELSH/USD:median,VELAR/USD:median,ALEX/USD:median"
	if got := strings.Join(keys, ","); got != want {
		t.Fatalf("groups = %s, want %s", got, want)
	}
}

// The test copy must stay the shipped configuration with one group added.
func TestBitflowConfigWithUSDCxMatchesShipped(t *testing.T) {
	shipped := readBitflowConfigFile(t)
	extended := readBitflowConfigWithUSDCx(t)

	if !reflect.DeepEqual(extended.Bases, shipped.Bases) {
		t.Fatalf("bases differ: %v vs %v", extended.Bases, shipped.Bases)
	}
	if len(extended.Groups) != len(shipped.Groups)+1 {
		t.Fatalf("groups = %d, want %d", len(extended.Groups), len(shipped.Groups)+1)
	}
	if !reflect.DeepEqual(extended.Groups[:len(shipped.Groups)], shipped.Groups) {
		t.Fatal("shared groups differ from the shipped configuration")
	}
	last := extended.Groups[len(extended.Groups)-1]
	if last.Key != "USDCx/USD" || last.Method != models.BitflowMethodPeg {
		t.Fatalf("extra group = %s:%s", last.Key, last.Method)
	}
}

func TestBitflowConfigValidation(t *testing.T) {
	valid := func() models.BitflowConfig {
		return models.BitflowConfig{
			Bases: testBases(),
			Groups: []models.BitflowGroup{
				medianGroup("sBTC/USD", 1, usdcPool("a")),
				{Key: "USDCx/USD", Method: models.BitflowMethodPeg, PegBase: "USDC", PegBand: 0.03, MinPools: 1, Pools: []models.BitflowPool{usdcxLeg("leg")}},
			},
		}
	}
	if err := valid().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for _, kind := range []string{models.BitflowKindXYK, models.BitflowKindVelar, models.BitflowKindAlex} {
		config := valid()
		config.Groups[0].Pools[0].Kind = kind
		if err := config.Validate(); err != nil {
			t.Fatalf("kind %s rejected: %v", kind, err)
		}
	}

	tests := []struct {
		name   string
		change func(c *models.BitflowConfig)
	}{
		{"no groups", func(c *models.BitflowConfig) { c.Groups = nil }},
		{"leg base is a key this source publishes", func(c *models.BitflowConfig) {
			c.Bases["SBTC"] = models.BitflowBase{Key: "sBTC/USD", MaxAgeSeconds: 900}
			c.Groups[1].Pools[0].Base = "SBTC"
		}},
		{"peg leg checked against its own peg base", func(c *models.BitflowConfig) { c.Groups[1].Pools[0].Base = "USDC" }},
		{"peg base is a key this source publishes", func(c *models.BitflowConfig) {
			c.Bases["USDC"] = models.BitflowBase{Key: "sBTC/USD", MaxAgeSeconds: 900}
		}},
		{"peg without band", func(c *models.BitflowConfig) { c.Groups[1].PegBand = 0 }},
		{"unknown peg base", func(c *models.BitflowConfig) { c.Groups[1].PegBase = "DAI" }},
		{"unknown base", func(c *models.BitflowConfig) { c.Groups[0].Pools[0].Base = "DAI" }},
		{"base without age limit", func(c *models.BitflowConfig) { c.Bases["STX"] = models.BitflowBase{Key: "STX/USD"} }},
		{"unknown method", func(c *models.BitflowConfig) { c.Groups[0].Method = "twap" }},
		{"unsupported kind", func(c *models.BitflowConfig) { c.Groups[0].Pools[0].Kind = "stableswap" }},
		{"bad PricedIs", func(c *models.BitflowConfig) { c.Groups[0].Pools[0].PricedIs = "z" }},
		{"MinPools zero", func(c *models.BitflowConfig) { c.Groups[0].MinPools = 0 }},
		{"negative window", func(c *models.BitflowConfig) { c.Groups[0].WindowSeconds = -1 }},
		{"MinPools above pool count", func(c *models.BitflowConfig) { c.Groups[0].MinPools = 2 }},
		{"no depth band", func(c *models.BitflowConfig) { c.Groups[0].Pools[0].DepthBand = 0 }},
		{"no minimum depth", func(c *models.BitflowConfig) { c.Groups[0].Pools[0].MinDepthUSD = 0 }},
		{"duplicate key", func(c *models.BitflowConfig) { c.Groups[1].Key = "sBTC/USD" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := valid()
			tt.change(&config)
			if err := config.Validate(); err == nil {
				t.Fatal("invalid config accepted")
			}
		})
	}
}

func TestDlmmMidDepthOnFixtures(t *testing.T) {
	tests := []struct {
		poolID       string
		decimalsX    int
		decimalsY    int
		wantMid      float64
		yUSD         float64
		wantOverUSD  float64 // both sides hold more than this, or
		wantUnderUSD float64 // one side holds less than this
	}{
		{poolSbtcUsdcxV3, 8, 6, fixtureMidSbtcUsdcxV3, 1, 3000, 0},
		{poolStxSbtc, 6, 8, fixtureMidStxSbtc, testSTX / fixtureMidStxSbtc, 3000, 0},
		{poolStstxStx, 6, 6, fixtureMidStstxStx, testSTX, 25000, 0},
		{poolStxUsdcx, 6, 6, fixtureMidStxUsdcx, 1, 1000, 0},
		{poolSbtcUsdcxV1, 8, 6, 46561.45032, 1, 0, 100},
		// Abandoned: a single bin far from the market, with no bid side.
		{poolSbtcUsdcxV2, 8, 6, 109108.98, 1, 0, 100},
	}
	for _, tt := range tests {
		t.Run(strings.TrimPrefix(tt.poolID, bitflowDeployer), func(t *testing.T) {
			pool := models.BitflowPool{PoolID: tt.poolID, DecimalsX: tt.decimalsX, DecimalsY: tt.decimalsY, DepthBand: 0.02}
			mid, bidY, askY, err := dlmmMidDepth(fixtureBins(t, tt.poolID), pool)
			if err != nil {
				t.Fatalf("dlmmMidDepth: %v", err)
			}
			if !near(mid, tt.wantMid) {
				t.Fatalf("mid = %v, want %v", mid, tt.wantMid)
			}
			bidUSD, askUSD := bidY*tt.yUSD, askY*tt.yUSD
			if tt.wantOverUSD > 0 && (bidUSD < tt.wantOverUSD || askUSD < tt.wantOverUSD) {
				t.Fatalf("depth $%.0f / $%.0f, want both above $%.0f", bidUSD, askUSD, tt.wantOverUSD)
			}
			if tt.wantUnderUSD > 0 && bidUSD >= tt.wantUnderUSD && askUSD >= tt.wantUnderUSD {
				t.Fatalf("depth $%.0f / $%.0f, want one side under $%.0f", bidUSD, askUSD, tt.wantUnderUSD)
			}
		})
	}
}

func TestDlmmMidDepthRejectsBadBins(t *testing.T) {
	pool := models.BitflowPool{DecimalsX: 8, DecimalsY: 6, DepthBand: 0.02}
	active := int64(1)
	tests := []struct {
		name string
		bins bitflowBinsResponse
	}{
		{"no active bin id", bitflowBinsResponse{Bins: []bitflowBin{{BinID: 1, Price: "100", ReserveX: "1", ReserveY: "1"}}}},
		{"active bin missing", bitflowBinsResponse{ActiveBinID: &active, Bins: []bitflowBin{{BinID: 2, Price: "100", ReserveX: "1", ReserveY: "1"}}}},
		{"zero price", bitflowBinsResponse{ActiveBinID: &active, Bins: []bitflowBin{{BinID: 1, Price: "0", ReserveX: "1", ReserveY: "1"}}}},
		{"price not a number", bitflowBinsResponse{ActiveBinID: &active, Bins: []bitflowBin{{BinID: 1, Price: "abc", ReserveX: "1", ReserveY: "1"}}}},
		{"negative reserve", bitflowBinsResponse{ActiveBinID: &active, Bins: []bitflowBin{{BinID: 1, Price: "100", ReserveX: "-5", ReserveY: "1"}}}},
		{"reserve not a number", bitflowBinsResponse{ActiveBinID: &active, Bins: []bitflowBin{{BinID: 1, Price: "100", ReserveX: "1", ReserveY: ""}}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, _, err := dlmmMidDepth(tt.bins, pool); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestCpmmMidDepth(t *testing.T) {
	pool := models.BitflowPool{DecimalsX: 8, DecimalsY: 6, DepthBand: 0.02}

	// 2 X against 90,000 Y.
	mid, bidY, askY, err := cpmmMidDepth(bitflowPoolRecord{ReserveX: "200000000", ReserveY: "90000000000"}, pool)
	if err != nil {
		t.Fatalf("cpmmMidDepth: %v", err)
	}
	if !near(mid, 45000) || !near(bidY, 900) || !near(askY, 900) {
		t.Fatalf("mid, bid, ask = %v, %v, %v; want 45000, 900, 900", mid, bidY, askY)
	}

	for _, record := range []bitflowPoolRecord{
		{ReserveX: "0", ReserveY: "90000000000"},
		{ReserveX: "200000000", ReserveY: "0"},
		{ReserveX: "", ReserveY: "1"},
	} {
		if _, _, _, err := cpmmMidDepth(record, pool); err == nil {
			t.Fatalf("reserves %q / %q accepted", record.ReserveX, record.ReserveY)
		}
	}
}

func TestBitflowMedian(t *testing.T) {
	tests := []struct {
		name   string
		values []float64
		want   float64
	}{
		{"single", []float64{5}, 5},
		{"two", []float64{1, 3}, 2},
		{"wick is ignored", []float64{47000, 47100, 23000}, 47000},
		{"four", []float64{4, 1, 3, 2}, 2.5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := median(tt.values); got != tt.want {
				t.Fatalf("median = %v, want %v", got, tt.want)
			}
		})
	}
}

// Runs the shipped configuration over the recorded API state. The STX/sBTC
// pool only passes the depth gate when sBTC, its Y token, is valued at
// base / mid; base * mid would value its depth at a fraction of a cent.
func TestBitflowUpdateValuesOnFixtures(t *testing.T) {
	api := newFixtureBitflowAPI(t)
	scraper := testBitflowScraper(t, api, readBitflowConfigWithUSDCx(t), defaultBases())

	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues: %v", err)
	}

	// sBTC: the v1 sBTC/USDCx pool is nearly empty and gated out, which leaves
	// the v3 pool and the inverted STX/sBTC pool.
	sbtcV3 := fixtureMidSbtcUsdcxV3 * testUSDC
	sbtcViaStx := testSTX / fixtureMidStxSbtc
	want := map[string]BitflowQuote{
		"sBTC/USD":  {Value: (sbtcV3 + sbtcViaStx) / 2, Pools: 2},
		"stSTX/USD": {Value: fixtureMidStstxStx * testSTX, Pools: 1},
		// The legs imply about 1.0004; the key carries USDC/USD itself.
		"USDCx/USD": {Value: testUSDC, Pools: 2},
	}

	got := sentBitflowQuotes(t, scraper)
	if len(got) != len(want) {
		t.Fatalf("sent %v, want %d quotes", got, len(want))
	}
	for key, wantQuote := range want {
		quote, ok := got[key]
		if !ok {
			t.Fatalf("no quote for %s", key)
		}
		if !near(quote.Value, wantQuote.Value) || quote.Pools != wantQuote.Pools {
			t.Errorf("%s = %v from %d pools, want %v from %d", key, quote.Value, quote.Pools, wantQuote.Value, wantQuote.Pools)
		}
		if !quote.Time.Equal(bitflowTestNow) || quote.Height != fixtureHeight {
			t.Errorf("%s time %v height %d, want %v %d", key, quote.Time, quote.Height, bitflowTestNow, fixtureHeight)
		}
	}
}

func TestBitflowAbandonedPoolIsGated(t *testing.T) {
	api := newFixtureBitflowAPI(t)
	abandoned := models.BitflowPool{
		PoolID: poolSbtcUsdcxV2, Kind: models.BitflowKindDLMM, PricedIs: models.BitflowPricedX,
		DecimalsX: 8, DecimalsY: 6, Base: "USDC", DepthBand: 0.02, MinDepthUSD: 3000,
	}
	config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 1, abandoned)}}
	scraper := testBitflowScraper(t, api, config, defaultBases())

	assertNoValues(t, scraper, scraper.UpdateValues())
}

func TestBitflowPoolStatusGate(t *testing.T) {
	tests := []struct {
		name   string
		change func(record *bitflowPoolRecord)
		listed bool
	}{
		{"disabled", func(r *bitflowPoolRecord) { r.PoolStatus = "disabled" }, true},
		{"not quotable", func(r *bitflowPoolRecord) { r.Quotable = false }, true},
		{"other amm type", func(r *bitflowPoolRecord) { r.AmmType = "stableswapv2" }, true},
		{"not listed", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeBitflowAPI(t)
			good, bad := usdcPool("good"), usdcPool("bad")
			api.addPool(good, 47000, 10, 500000)
			api.addPool(bad, 23000, 10, 500000)
			api.set(func() {
				if !tt.listed {
					delete(api.pools, bad.PoolID)
					return
				}
				record := api.pools[bad.PoolID]
				tt.change(&record)
				api.pools[bad.PoolID] = record
			})
			config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 1, good, bad)}}
			scraper := testBitflowScraper(t, api, config, defaultBases())

			if err := scraper.UpdateValues(); err != nil {
				t.Fatalf("UpdateValues: %v", err)
			}
			quote := sentBitflowQuotes(t, scraper)["sBTC/USD"]
			if !near(quote.Value, 47000*testUSDC) || quote.Pools != 1 {
				t.Fatalf("sBTC/USD = %v from %d pools, want only the good pool", quote.Value, quote.Pools)
			}
		})
	}
}

func TestBitflowStatusGates(t *testing.T) {
	tests := []struct {
		name   string
		change func(api *fakeBitflowAPI)
	}{
		{"not ready", func(api *fakeBitflowAPI) { api.status.Ready = false }},
		{"tip lag", func(api *fakeBitflowAPI) { api.status.TipLag = 5 }},
		{"no state height", func(api *fakeBitflowAPI) { api.status.StateHeight = 0 }},
		{"hiro ahead", func(api *fakeBitflowAPI) { api.hiroTip = api.status.ChainTip + 10 }},
		{"hiro without tip", func(api *fakeBitflowAPI) { api.hiroTip = 0 }},
		{"hiro 500", func(api *fakeBitflowAPI) {
			api.overrides["/v2/info"] = fakeResponse{http.StatusInternalServerError, "error"}
		}},
		{"status 500", func(api *fakeBitflowAPI) {
			api.overrides["/api/quotes/v2/status"] = fakeResponse{http.StatusInternalServerError, "error"}
		}},
		{"status malformed", func(api *fakeBitflowAPI) {
			api.overrides["/api/quotes/v2/status"] = fakeResponse{http.StatusOK, `{"ready": tru`}
		}},
		{"status of another shape", func(api *fakeBitflowAPI) {
			api.overrides["/api/quotes/v2/status"] = fakeResponse{http.StatusOK, `{"message":"ok"}`}
		}},
		{"pools 502", func(api *fakeBitflowAPI) {
			api.overrides["/api/quotes/v2/pools"] = fakeResponse{http.StatusBadGateway, "<html>"}
		}},
		{"pools malformed", func(api *fakeBitflowAPI) {
			api.overrides["/api/quotes/v2/pools"] = fakeResponse{http.StatusOK, `[1,2`}
		}},
		{"bins 500", func(api *fakeBitflowAPI) {
			api.overrides["/api/quotes/v2/bins/SP000.a"] = fakeResponse{http.StatusInternalServerError, "error"}
		}},
		{"bins unsuccessful", func(api *fakeBitflowAPI) {
			api.overrides["/api/quotes/v2/bins/SP000.a"] = fakeResponse{http.StatusOK, `{"success":false,"pool_id":"SP000.a","bins":[],"error":"x"}`}
		}},
		{"bins malformed", func(api *fakeBitflowAPI) {
			api.overrides["/api/quotes/v2/bins/SP000.a"] = fakeResponse{http.StatusOK, `{"success":true,"bins":"none"}`}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeBitflowAPI(t)
			pool := usdcPool("a")
			api.addPool(pool, 47000, 10, 500000)
			config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 1, pool)}}
			scraper := testBitflowScraper(t, api, config, defaultBases())

			api.set(func() { tt.change(api) })
			assertNoValues(t, scraper, scraper.UpdateValues())

			// The failed poll leaves nothing behind: the next one recovers.
			api.set(func() {
				api.status = bitflowStatus{Ready: true, ChainTip: 100, StateHeight: 100}
				api.hiroTip = 100
				api.overrides = make(map[string]fakeResponse)
			})
			if err := scraper.UpdateValues(); err != nil {
				t.Fatalf("UpdateValues after recovery: %v", err)
			}
			if quote := sentBitflowQuotes(t, scraper)["sBTC/USD"]; !near(quote.Value, 47000*testUSDC) {
				t.Fatalf("sBTC/USD after recovery = %v", quote.Value)
			}
		})
	}
}

func TestBitflowTimeoutSendsNothing(t *testing.T) {
	api := newFakeBitflowAPI(t)
	pool := usdcPool("a")
	api.addPool(pool, 47000, 10, 500000)
	config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 1, pool)}}
	scraper := testBitflowScraper(t, api, config, defaultBases())
	scraper.httpClient.Timeout = 20 * time.Millisecond

	api.set(func() { api.delay = 100 * time.Millisecond })
	assertNoValues(t, scraper, scraper.UpdateValues())

	api.set(func() { api.delay = 0 })
	scraper.httpClient.Timeout = 5 * time.Second
	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues after recovery: %v", err)
	}
}

// An unchanged height is not a new observation, even when the price is the same.
func TestBitflowSendsOncePerStateHeight(t *testing.T) {
	api := newFakeBitflowAPI(t)
	pool := usdcPool("a")
	api.addPool(pool, 47000, 10, 500000)
	config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 1, pool)}}
	scraper := testBitflowScraper(t, api, config, defaultBases())

	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("first poll: %v", err)
	}
	if len(sentBitflowQuotes(t, scraper)) != 1 {
		t.Fatal("first poll sent no quote")
	}

	assertNoValues(t, scraper, scraper.UpdateValues())

	api.set(func() { api.status.StateHeight, api.status.ChainTip, api.hiroTip = 101, 101, 101 })
	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("poll at new height: %v", err)
	}
	if quote := sentBitflowQuotes(t, scraper)["sBTC/USD"]; quote.Height != 101 {
		t.Fatalf("height = %d, want 101", quote.Height)
	}
}

// A group that was gated at a height is priced again at the same height once
// it qualifies; only a sent value consumes the height.
func TestBitflowGatedGroupDoesNotConsumeHeight(t *testing.T) {
	api := newFakeBitflowAPI(t)
	pool := usdcPool("a")
	api.addPool(pool, 47000, 0.0001, 10)
	config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 1, pool)}}
	scraper := testBitflowScraper(t, api, config, defaultBases())

	assertNoValues(t, scraper, scraper.UpdateValues())

	api.addPool(pool, 47000, 10, 500000)
	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues: %v", err)
	}
}

func TestBitflowMinPools(t *testing.T) {
	api := newFixtureBitflowAPI(t)
	// Only the v3 pool is left to price sBTC.
	api.set(func() {
		record := api.pools[poolStxSbtc]
		record.PoolStatus = "disabled"
		api.pools[poolStxSbtc] = record
	})
	config := readBitflowConfigFile(t)
	config.Groups[0].MinPools = 2
	scraper := testBitflowScraper(t, api, config, defaultBases())

	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues: %v", err)
	}
	got := sentBitflowQuotes(t, scraper)
	if _, ok := got["sBTC/USD"]; ok {
		t.Fatalf("sBTC/USD sent from one pool: %v", got["sBTC/USD"])
	}
	if _, ok := got["stSTX/USD"]; !ok {
		t.Fatal("stSTX/USD not sent")
	}
}

func TestBitflowMedianAcrossPools(t *testing.T) {
	api := newFakeBitflowAPI(t)
	a, b, wick := usdcPool("a"), usdcPool("b"), usdcPool("wick")
	api.addPool(a, 47000, 10, 500000)
	api.addPool(b, 47100, 10, 500000)
	api.addPool(wick, 23000, 10, 500000)
	config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 2, a, b, wick)}}
	scraper := testBitflowScraper(t, api, config, fakeBases{"USDC/USD": freshBase(1)})

	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues: %v", err)
	}
	quote := sentBitflowQuotes(t, scraper)["sBTC/USD"]
	if !near(quote.Value, 47000) || quote.Pools != 3 {
		t.Fatalf("sBTC/USD = %v from %d pools, want 47000 from 3", quote.Value, quote.Pools)
	}
}

func TestBitflowBasePriceGate(t *testing.T) {
	stale := freshBase(testUSDC)
	stale.timestamp = big.NewInt(bitflowTestNow.Unix() - 3601)
	noTime := freshBase(testUSDC)
	noTime.timestamp = nil
	zeroTime := freshBase(testUSDC)
	zeroTime.timestamp = big.NewInt(0)

	tests := []struct {
		name string
		base *fakeBaseValue
	}{
		{"zero value", &fakeBaseValue{value: big.NewInt(0), timestamp: big.NewInt(bitflowTestNow.Unix())}},
		{"nil value", &fakeBaseValue{timestamp: big.NewInt(bitflowTestNow.Unix())}},
		{"older than the limit", &stale},
		{"nil timestamp", &noTime},
		{"zero timestamp", &zeroTime},
		{"read error", &fakeBaseValue{err: errors.New("ThresholdNotMet")}},
		{"key not on the metacontract", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeBitflowAPI(t)
			viaUSDC := usdcPool("a")
			viaSTX := models.BitflowPool{
				PoolID: "SP000.stx", Kind: models.BitflowKindDLMM, PricedIs: models.BitflowPricedX,
				DecimalsX: 6, DecimalsY: 6, Base: "STX", DepthBand: 0.02, MinDepthUSD: 3000,
			}
			api.addPool(viaUSDC, 47000, 10, 500000)
			api.addPool(viaSTX, 1.2, 500000, 500000)
			config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{
				medianGroup("sBTC/USD", 1, viaUSDC),
				medianGroup("stSTX/USD", 1, viaSTX),
			}}

			bases := defaultBases()
			delete(bases, "USDC/USD")
			if tt.base != nil {
				bases["USDC/USD"] = *tt.base
			}
			// onlyHost fails the test on any request to another price API.
			scraper := testBitflowScraper(t, api, config, bases)

			if err := scraper.UpdateValues(); err != nil {
				t.Fatalf("UpdateValues: %v", err)
			}
			got := sentBitflowQuotes(t, scraper)
			if _, ok := got["sBTC/USD"]; ok {
				t.Fatalf("sBTC/USD sent without a valid USDC/USD: %v", got["sBTC/USD"])
			}
			if quote := got["stSTX/USD"]; !near(quote.Value, 1.2*testSTX) {
				t.Fatalf("stSTX/USD = %v, want %v", quote.Value, 1.2*testSTX)
			}
		})
	}
}

func TestBitflowBaseAtTheAgeLimitIsAccepted(t *testing.T) {
	api := newFakeBitflowAPI(t)
	pool := usdcPool("a")
	api.addPool(pool, 47000, 10, 500000)
	config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 1, pool)}}
	base := freshBase(testUSDC)
	base.timestamp = big.NewInt(bitflowTestNow.Unix() - 3600)
	scraper := testBitflowScraper(t, api, config, fakeBases{"USDC/USD": base})

	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues: %v", err)
	}
}

func TestBitflowPeg(t *testing.T) {
	stale := freshBase(testUSDC)
	stale.timestamp = big.NewInt(bitflowTestNow.Unix() - 3601)

	tests := []struct {
		name string
		// USD prices of USDCx implied by the two legs; 0 leaves a leg without depth.
		legs    [2]float64
		usdc    fakeBaseValue
		minPool int
		want    float64 // 0: nothing sent for USDCx
	}{
		{"inside the band sends the peg, not the median", [2]float64{0.999, 1.004}, freshBase(testUSDC), 1, testUSDC},
		{"outside the band", [2]float64{0.95, 0.96}, freshBase(testUSDC), 1, 0},
		{"above the band", [2]float64{1.04, 1.05}, freshBase(testUSDC), 1, 0},
		{"one leg qualifies", [2]float64{1.001, 0}, freshBase(testUSDC), 1, testUSDC},
		{"one leg qualifies, two needed", [2]float64{1.001, 0}, freshBase(testUSDC), 2, 0},
		{"no leg qualifies", [2]float64{0, 0}, freshBase(testUSDC), 1, 0},
		{"peg base too old", [2]float64{0.999, 1.004}, stale, 1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := newFakeBitflowAPI(t)
			legs := []models.BitflowPool{usdcxLeg("leg0"), usdcxLeg("leg1")}
			for i, leg := range legs {
				if tt.legs[i] == 0 {
					api.addPool(leg, 0.2, 1, 1)
					continue
				}
				// The pool quotes USDCx per STX, so USDCx costs STX/USD / mid.
				api.addPool(leg, testSTX/tt.legs[i], 500000, 100000)
			}
			other := models.BitflowPool{
				PoolID: "SP000.ststx", Kind: models.BitflowKindDLMM, PricedIs: models.BitflowPricedX,
				DecimalsX: 6, DecimalsY: 6, Base: "STX", DepthBand: 0.02, MinDepthUSD: 3000,
			}
			api.addPool(other, 1.2, 500000, 500000)
			config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{
				{Key: "USDCx/USD", Method: models.BitflowMethodPeg, PegBase: "USDC", PegBand: 0.03, MinPools: tt.minPool, Pools: legs},
				medianGroup("stSTX/USD", 1, other),
			}}
			bases := defaultBases()
			bases["USDC/USD"] = tt.usdc
			scraper := testBitflowScraper(t, api, config, bases)

			if err := scraper.UpdateValues(); err != nil {
				t.Fatalf("UpdateValues: %v", err)
			}
			got := sentBitflowQuotes(t, scraper)
			if _, ok := got["stSTX/USD"]; !ok {
				t.Fatal("stSTX/USD not sent")
			}
			quote, sent := got["USDCx/USD"]
			if tt.want == 0 {
				if sent {
					t.Fatalf("USDCx/USD sent: %v", quote.Value)
				}
				return
			}
			if !sent || quote.Value != tt.want {
				t.Fatalf("USDCx/USD = %v (sent %v), want exactly %v", quote.Value, sent, tt.want)
			}
		})
	}
}

func TestBitflowAPIKeyOnlyGoesToBitflow(t *testing.T) {
	api := newFakeBitflowAPI(t)
	pool := usdcPool("a")
	api.addPool(pool, 47000, 10, 500000)
	config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 1, pool)}}
	scraper := testBitflowScraper(t, api, config, defaultBases())
	scraper.apiKey = "test-key"

	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues: %v", err)
	}
	for path, key := range api.apiKeys {
		want := "test-key"
		if path == "/v2/info" {
			want = ""
		}
		if key != want {
			t.Errorf("X-API-Key on %s = %q, want %q", path, key, want)
		}
	}
	if len(api.apiKeys) != 4 {
		t.Fatalf("requests to %d paths, want 4", len(api.apiKeys))
	}
}

func TestBitflowHiroCheckEvery(t *testing.T) {
	api := newFakeBitflowAPI(t)
	pool := usdcPool("a")
	api.addPool(pool, 47000, 10, 500000)
	config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{medianGroup("sBTC/USD", 1, pool)}}
	scraper := testBitflowScraper(t, api, config, defaultBases())
	scraper.hiroCheckEvery = 2

	// Hiro is down. Polls 1 and 3 check it, poll 2 does not.
	api.set(func() { api.overrides["/v2/info"] = fakeResponse{http.StatusInternalServerError, "error"} })
	assertNoValues(t, scraper, scraper.UpdateValues())
	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("second poll: %v", err)
	}
	sentBitflowQuotes(t, scraper)
	api.set(func() { api.status.StateHeight, api.status.ChainTip = 101, 101 })
	assertNoValues(t, scraper, scraper.UpdateValues())
}

// Bid depth is the Y held at or below the mid, ask depth the X held at or
// above it valued at each bin's price. Bins outside the band do not count.
func TestDlmmMidDepthSides(t *testing.T) {
	pool := models.BitflowPool{DecimalsX: 6, DecimalsY: 6, DepthBand: 0.02}
	active := int64(0)
	bins := bitflowBinsResponse{ActiveBinID: &active, Bins: []bitflowBin{
		{BinID: -3, Price: "97000000", ReserveX: "0", ReserveY: "9000000000"},      // outside the band
		{BinID: -1, Price: "99000000", ReserveX: "0", ReserveY: "300000000"},       // 300 Y
		{BinID: 0, Price: "100000000", ReserveX: "50000000", ReserveY: "70000000"}, // 50 X, 70 Y
		{BinID: 1, Price: "101000000", ReserveX: "200000000", ReserveY: "0"},       // 200 X
		{BinID: 3, Price: "103000000", ReserveX: "9000000000", ReserveY: "0"},      // outside the band
	}}

	mid, bidY, askY, err := dlmmMidDepth(bins, pool)
	if err != nil {
		t.Fatalf("dlmmMidDepth: %v", err)
	}
	if wantBid, wantAsk := 300.0+70, 50*1.0+200*1.01; !near(mid, 1) || !near(bidY, wantBid) || !near(askY, wantAsk) {
		t.Fatalf("mid, bid, ask = %v, %v, %v; want 1, %v, %v", mid, bidY, askY, wantBid, wantAsk)
	}
}

// The shipped configuration leaves USDCx/USD out of the first release.
func TestBitflowShippedConfigOnFixtures(t *testing.T) {
	api := newFixtureBitflowAPI(t)
	scraper := testBitflowScraper(t, api, readBitflowConfigFile(t), defaultBases())

	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues: %v", err)
	}
	got := sentBitflowQuotes(t, scraper)
	if len(got) != 2 {
		t.Fatalf("sent %v, want 2 quotes", got)
	}
	for _, key := range []string{"sBTC/USD", "stSTX/USD"} {
		if quote, ok := got[key]; !ok || quote.Value <= 0 {
			t.Fatalf("%s not sent: %v", key, got)
		}
	}
}

// WELSH, VELAR and ALEX publish a time median, so the first poll only fills
// their windows. Their pool prices are checked here without the window.
func TestBitflowThinTokensOnFixtures(t *testing.T) {
	api := newFixtureBitflowAPI(t)
	config := readBitflowConfigFile(t)
	for i := range config.Groups {
		config.Groups[i].WindowSeconds = 0
	}
	scraper := testBitflowScraper(t, api, config, defaultBases())

	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues: %v", err)
	}
	got := sentBitflowQuotes(t, scraper)
	want := map[string]float64{
		"WELSH/USD": 22706013683.0 / 62430575708979.0 * testSTX,
		"VELAR/USD": 12823178456.0 / 23876864190435.0 * testSTX,
		// STX is token X of the ALEX pool, so the price is inverted.
		"ALEX/USD": 15499128230877.0 / 3380999893136265.0 * testSTX,
	}
	for key, value := range want {
		if quote, ok := got[key]; !ok || !near(quote.Value, value) || quote.Pools != 1 {
			t.Errorf("%s = %v, want %v from 1 pool", key, got[key], value)
		}
	}
}

func TestBitflowWindowMedian(t *testing.T) {
	api := newFakeBitflowAPI(t)
	pool := usdcPool("a")
	group := medianGroup("sBTC/USD", 1, pool)
	group.WindowSeconds = 1200
	config := models.BitflowConfig{Bases: testBases(), Groups: []models.BitflowGroup{group}}
	scraper := testBitflowScraper(t, api, config, defaultBases())

	now := bitflowTestNow
	scraper.now = func() time.Time { return now }
	height := int64(100)
	step := func(seconds int, mid float64) {
		now = now.Add(time.Duration(seconds) * time.Second)
		height++
		api.addPool(pool, mid, 10, 500000)
		api.set(func() { api.status.StateHeight, api.status.ChainTip, api.hiroTip = height, height, height })
	}
	wantValue := func(mid float64) {
		t.Helper()
		if err := scraper.UpdateValues(); err != nil {
			t.Fatalf("UpdateValues: %v", err)
		}
		if quote := sentBitflowQuotes(t, scraper)["sBTC/USD"]; !near(quote.Value, mid*testUSDC) || quote.Height != height {
			t.Fatalf("sent %v at height %d, want %v at %d", quote.Value, quote.Height, mid*testUSDC, height)
		}
	}

	// Nothing is sent until the window spans half its length, and a height is
	// only counted once.
	step(0, 47000)
	assertNoValues(t, scraper, scraper.UpdateValues())
	assertNoValues(t, scraper, scraper.UpdateValues())
	if n := len(scraper.windows["sBTC/USD"]); n != 1 {
		t.Fatalf("window holds %d values after two polls at one height, want 1", n)
	}
	step(300, 47000)
	assertNoValues(t, scraper, scraper.UpdateValues())
	step(300, 47000)
	wantValue(47000)

	// A price that doubles does not move the median until it has held for
	// more than half the window.
	step(300, 94000)
	wantValue(47000)
	assertNoValues(t, scraper, scraper.UpdateValues())
	step(300, 94000)
	wantValue(47000)
	step(300, 94000)
	wantValue(94000)

	// After a gap longer than the window it has to fill again.
	step(1300, 47000)
	assertNoValues(t, scraper, scraper.UpdateValues())
}
