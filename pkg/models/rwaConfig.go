package models

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/diadata-org/decentral-data-feeder/pkg/utils"
)

type RWAConfig struct {
	Stocks      []string `json:"Stocks"`
	FX          []string `json:"FX"`
	Commodities []string `json:"Commodities"`
	ETF         []string `json:"ETF"`
}

type RWAWSConfig struct {
	HK_Stocks           []string           `json:"HK_Stocks"`
	US_Stocks           []string           `json:"US_Stocks"`
	FX                  []string           `json:"FX"`
	Crypto              []string           `json:"Crypto"`
	Commodities         []string           `json:"Commodities"`
	US_ETF              []string           `json:"US_ETF"`
	DeviationThresholds map[string]float64 `json:"DeviationThresholds"`
}

type BeloConfig struct {
	Pairs []string `json:"Pairs"`
}

type XLSDConfig struct {
	Tokens []string `json:"Tokens"`
}

type DenarioConfig struct {
	Prices   []string `json:"Prices"`
	Reserves []string `json:"Reserves"`
}

func GetRWAConfig(filename string, branch string) (c RWAConfig, err error) {

	data, err := utils.ReadFile(filename, branch)
	if err != nil {
		return
	}
	err = json.Unmarshal(data, &c)
	return
}

func GetRWAWSConfig(filename string, branch string) (c RWAWSConfig, err error) {
	data, err := utils.ReadFile(filename, branch)
	if err != nil {
		return
	}
	err = json.Unmarshal(data, &c)
	return
}

func GetBeloConfig(filename string, branch string) (c BeloConfig, err error) {

	data, err := utils.ReadFile(filename, branch)
	if err != nil {
		return
	}
	err = json.Unmarshal(data, &c)
	return

}

func GetXLSDConfig(filename string, branch string) (c XLSDConfig, err error) {

	data, err := utils.ReadFile(filename, branch)
	if err != nil {
		return
	}

	err = json.Unmarshal(data, &c)
	return

}

func GetDenarioConfig(filename string, branch string) (c DenarioConfig, err error) {

	data, err := utils.ReadFile(filename, branch)
	if err != nil {
		return
	}

	err = json.Unmarshal(data, &c)
	return

}

const (
	BitflowKindDLMM     = "dlmm"
	BitflowKindXYK      = "xyk"
	BitflowMethodMedian = "median"
	BitflowMethodPeg    = "peg"
	BitflowPricedX      = "x"
	BitflowPricedY      = "y"
)

type BitflowBase struct {
	Key           string `json:"Key"`
	MaxAgeSeconds int64  `json:"MaxAgeSeconds"`
}

type BitflowPool struct {
	PoolID      string  `json:"PoolID"`
	Kind        string  `json:"Kind"`
	PricedIs    string  `json:"PricedIs"`
	DecimalsX   int     `json:"DecimalsX"`
	DecimalsY   int     `json:"DecimalsY"`
	Base        string  `json:"Base"`
	DepthBand   float64 `json:"DepthBand"`
	MinDepthUSD float64 `json:"MinDepthUSD"`
}

type BitflowGroup struct {
	Key      string        `json:"Key"`
	Method   string        `json:"Method"`
	PegBase  string        `json:"PegBase"`
	PegBand  float64       `json:"PegBand"`
	MinPools int           `json:"MinPools"`
	Pools    []BitflowPool `json:"Pools"`
}

type BitflowConfig struct {
	Bases  map[string]BitflowBase `json:"Bases"`
	Groups []BitflowGroup         `json:"Groups"`
}

func GetBitflowConfig(filename string, branch string) (c BitflowConfig, err error) {

	data, err := utils.ReadFile(filename, branch)
	if err != nil {
		return
	}

	return ParseBitflowConfig(data)

}

func ParseBitflowConfig(data []byte) (c BitflowConfig, err error) {
	if err = json.Unmarshal(data, &c); err != nil {
		return BitflowConfig{}, err
	}
	for i := range c.Groups {
		if c.Groups[i].Method == "" {
			c.Groups[i].Method = BitflowMethodMedian
		}
	}
	if err = c.Validate(); err != nil {
		return BitflowConfig{}, err
	}
	return
}

func (c BitflowConfig) Validate() error {
	if len(c.Groups) == 0 {
		return errors.New("bitflow config: no groups")
	}
	for name, base := range c.Bases {
		if base.Key == "" || base.MaxAgeSeconds <= 0 {
			return fmt.Errorf("bitflow config: base %s needs a Key and a positive MaxAgeSeconds", name)
		}
	}

	published := make(map[string]struct{}, len(c.Groups))
	for _, g := range c.Groups {
		if g.Key == "" {
			return errors.New("bitflow config: group without Key")
		}
		if _, ok := published[g.Key]; ok {
			return fmt.Errorf("bitflow config: duplicate group %s", g.Key)
		}
		published[g.Key] = struct{}{}
	}

	for _, g := range c.Groups {
		if g.MinPools < 1 {
			return fmt.Errorf("bitflow config: %s: MinPools must be at least 1", g.Key)
		}
		if len(g.Pools) < g.MinPools {
			return fmt.Errorf("bitflow config: %s: %d pools for MinPools %d", g.Key, len(g.Pools), g.MinPools)
		}
		switch g.Method {
		case BitflowMethodMedian:
		case BitflowMethodPeg:
			pegBase, ok := c.Bases[g.PegBase]
			if !ok {
				return fmt.Errorf("bitflow config: %s: unknown PegBase %q", g.Key, g.PegBase)
			}
			if _, ok := published[pegBase.Key]; ok {
				return fmt.Errorf("bitflow config: %s: PegBase %s is a key this source publishes", g.Key, pegBase.Key)
			}
			if g.PegBand <= 0 || g.PegBand >= 1 {
				return fmt.Errorf("bitflow config: %s: PegBand must be in (0, 1)", g.Key)
			}
		default:
			return fmt.Errorf("bitflow config: %s: unknown Method %q", g.Key, g.Method)
		}

		for _, p := range g.Pools {
			if p.PoolID == "" {
				return fmt.Errorf("bitflow config: %s: pool without PoolID", g.Key)
			}
			if p.Kind != BitflowKindDLMM && p.Kind != BitflowKindXYK {
				return fmt.Errorf("bitflow config: %s: unsupported Kind %q", p.PoolID, p.Kind)
			}
			if p.PricedIs != BitflowPricedX && p.PricedIs != BitflowPricedY {
				return fmt.Errorf("bitflow config: %s: PricedIs must be x or y", p.PoolID)
			}
			if p.DecimalsX < 0 || p.DecimalsX > 30 || p.DecimalsY < 0 || p.DecimalsY > 30 {
				return fmt.Errorf("bitflow config: %s: decimals out of range", p.PoolID)
			}
			if p.DepthBand <= 0 || p.DepthBand >= 1 {
				return fmt.Errorf("bitflow config: %s: DepthBand must be in (0, 1)", p.PoolID)
			}
			if p.MinDepthUSD <= 0 {
				return fmt.Errorf("bitflow config: %s: MinDepthUSD must be positive", p.PoolID)
			}
			base, ok := c.Bases[p.Base]
			if !ok {
				return fmt.Errorf("bitflow config: %s: unknown Base %q", p.PoolID, p.Base)
			}
			if _, ok := published[base.Key]; ok {
				return fmt.Errorf("bitflow config: %s: Base %s is a key this source publishes", p.PoolID, base.Key)
			}
			if g.Method == BitflowMethodPeg && p.Base == g.PegBase {
				return fmt.Errorf("bitflow config: %s: peg group %s is checked against its own PegBase", p.PoolID, g.Key)
			}
		}
	}
	return nil
}
