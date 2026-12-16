package scraper

import (
	"context"
	"math/big"
	"net/http"
	"os"
	"testing"
	"time"

	utils "github.com/diadata-org/decentral-data-feeder/pkg/utils"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
)

// Runs one poll of the shipped configuration against the live Bitflow API,
// Hiro and a crypto metacontract, and logs what would be published. Skipped
// unless BITFLOW_INTEGRATION=1; BLOCKCHAIN_NODE must point at the chain of
// BITFLOW_BASE_METACONTRACT_ADDRESS (default: Lasernet mainnet).
//
//	BITFLOW_INTEGRATION=1 BLOCKCHAIN_NODE=https://rpc.diadata.org go test ./pkg/scraper -run TestBitflowLive -v
func TestBitflowLive(t *testing.T) {
	if os.Getenv("BITFLOW_INTEGRATION") != "1" {
		t.Skip("set BITFLOW_INTEGRATION=1 to poll the live API")
	}

	client, err := ethclient.Dial(utils.Getenv("BLOCKCHAIN_NODE", "https://rpc.diadata.org"))
	if err != nil {
		t.Fatalf("dial node: %v", err)
	}
	defer client.Close()
	address := common.HexToAddress(utils.Getenv("BITFLOW_BASE_METACONTRACT_ADDRESS", bitflowDefaultBaseMetacontract))
	reader, err := newMetacontractBaseReader(address, client)
	if err != nil {
		t.Fatalf("bind metacontract: %v", err)
	}

	config := readBitflowConfigFile(t)
	for name, base := range config.Bases {
		value, timestamp, err := reader.GetValue(context.Background(), base.Key)
		if err != nil {
			t.Errorf("base %s: %v", base.Key, err)
			continue
		}
		price, _ := new(big.Float).Quo(new(big.Float).SetInt(value), big.NewFloat(1e18)).Float64()
		t.Logf("base %s: %s = %v, %v old (limit %ds)", name, base.Key, price, time.Since(time.Unix(timestamp.Int64(), 0)).Truncate(time.Second), base.MaxAgeSeconds)
	}

	scraper := &BitflowScraper{
		apiURL:          "https://bff.bitflowapis.finance/api",
		hiroURL:         "https://api.hiro.so",
		httpClient:      &http.Client{Timeout: 10 * time.Second},
		maxTipLag:       2,
		maxTipLagVsHiro: 3,
		hiroCheckEvery:  1,
		basePrecision:   18,
		bases:           reader,
		config:          config,
		lastHeight:      make(map[string]int64),
		now:             time.Now,
		dataChannel:     make(chan []byte, len(config.Groups)),
	}

	if err := scraper.UpdateValues(); err != nil {
		t.Fatalf("UpdateValues: %v", err)
	}
	for key, quote := range sentBitflowQuotes(t, scraper) {
		t.Logf("%s = %v from %d pools at height %d", key, quote.Value, quote.Pools, quote.Height)
	}
}
