package onchain

import (
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/diadata-org/decentral-data-feeder/pkg/scraper"
	"github.com/diadata-org/decentral-data-feeder/pkg/utils"
)

func TestCollect(t *testing.T) {
	t0 := time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		last       *publishedValue
		value      int64
		sourceTime time.Time
		want       bool
	}{
		{"first value with time", nil, 1, t0, true},
		{"first value without time", nil, 1, time.Time{}, true},
		{"value changed, newer time", &publishedValue{big.NewInt(1), t0}, 2, t0.Add(time.Second), true},
		{"value changed, same time", &publishedValue{big.NewInt(1), t0}, 2, t0, true},
		{"value changed, older time", &publishedValue{big.NewInt(1), t0}, 2, t0.Add(-time.Second), false},
		{"value unchanged, newer time", &publishedValue{big.NewInt(1), t0}, 1, t0.Add(time.Minute), true},
		{"no time, value changed", &publishedValue{big.NewInt(1), time.Time{}}, 2, time.Time{}, true},
		{"no time, value unchanged", &publishedValue{big.NewInt(1), time.Time{}}, 1, time.Time{}, false},
		{"no time, last had time, value changed", &publishedValue{big.NewInt(1), t0}, 2, time.Time{}, true},
		{"time, last had no time, value changed", &publishedValue{big.NewInt(1), time.Time{}}, 2, t0, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := updaterState{
				lastPublished: make(map[string]publishedValue),
				pending:       make(map[string]publishedValue),
			}
			if tt.last != nil {
				state.lastPublished["k"] = *tt.last
			}

			collect(&state, "k", big.NewInt(tt.value), tt.sourceTime)

			if got := len(state.keys) == 1; got != tt.want {
				t.Fatalf("collected = %v, want %v", got, tt.want)
			}
			if _, got := state.pending["k"]; got != tt.want {
				t.Fatalf("pending = %v, want %v", got, tt.want)
			}
			if tt.want && (state.values[0].Int64() != tt.value || !state.pending["k"].sourceTime.Equal(tt.sourceTime)) {
				t.Fatalf("got value %v time %v, want %v %v", state.values[0], state.pending["k"].sourceTime, tt.value, tt.sourceTime)
			}
		})
	}
}

// A Bitflow quote is marshalled by the source and unmarshalled by the updater.
// The same poll must not be published twice, and an unchanged price observed
// at a later poll must be.
func TestCollectBitflowQuote(t *testing.T) {
	poll := time.Date(2026, 12, 11, 8, 0, 0, 123456789, time.UTC)
	state := updaterState{
		lastPublished: make(map[string]publishedValue),
		pending:       make(map[string]publishedValue),
	}

	collectQuote := func(sent scraper.BitflowQuote) {
		data, err := json.Marshal(sent)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var quote scraper.BitflowQuote
		if err := json.Unmarshal(data, &quote); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		collect(&state, quote.Key, utils.ScaleFloat(quote.Value, 8), quote.Time)
	}

	collectQuote(scraper.BitflowQuote{Key: "sBTC/USD", Value: 46891.98, Time: poll, Height: 100, Pools: 2})
	if len(state.keys) != 1 || state.values[0].Cmp(big.NewInt(4689198000000)) != 0 {
		t.Fatalf("collected %v %v, want sBTC/USD scaled to 8 decimals", state.keys, state.values)
	}
	state.lastPublished["sBTC/USD"] = state.pending["sBTC/USD"]
	state.keys, state.values = nil, nil

	collectQuote(scraper.BitflowQuote{Key: "sBTC/USD", Value: 46891.98, Time: poll, Height: 100, Pools: 2})
	if len(state.keys) != 0 {
		t.Fatal("the same quote was collected twice")
	}

	collectQuote(scraper.BitflowQuote{Key: "sBTC/USD", Value: 46891.98, Time: poll.Add(time.Minute), Height: 101, Pools: 2})
	if len(state.keys) != 1 {
		t.Fatal("an unchanged value at a newer poll was not collected")
	}
}
