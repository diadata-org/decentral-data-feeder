package onchain

import (
	"encoding/json"
	"math/big"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/diadata-org/decentral-data-feeder/pkg/scraper"
	"github.com/diadata-org/decentral-data-feeder/pkg/utils"
	diaoraclev3 "github.com/diadata-org/lumina-library/contracts/lumina/diaoraclev3"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/sirupsen/logrus"
)

var (
	batchSizeOracleUpdate int

	txWorkerOnce sync.Once
	txWorkerCh   chan txWriteRequest
)

type publishedValue struct {
	value      *big.Int
	sourceTime time.Time
}

type txWriteRequest struct {
	contract diaoraclev3.DIAOracleV3
	opts     *bind.TransactOpts
	keys     []string
	values   []*big.Int
	resultCh chan txWriteResult
}

type txWriteResult struct {
	tx  *types.Transaction
	err error
}

type updaterState struct {
	keys          []string
	values        []*big.Int
	isFirstRun    bool
	lastPublished map[string]publishedValue
	pending       map[string]publishedValue
}

func init() {
	log = logrus.New()
	loglevel, err := logrus.ParseLevel(utils.Getenv("LOG_LEVEL_UPDATER", "info"))
	if err != nil {
		log.Errorf("Parse log level: %v.", err)
	}
	log.SetLevel(loglevel)

	batchSizeOracleUpdate, err = strconv.Atoi(utils.Getenv("BATCH_SIZE_ORACLE_UPDATE", "20"))
	if err != nil {
		log.Errorf("Parse BATCH_SIZE_ORACLE_UPDATE: %v. Using default value of 20", err)
		batchSizeOracleUpdate = 20
	}
	log.Infof("Batch size for oracle update: %d", batchSizeOracleUpdate)
}

func OracleUpdateExecutor(
	// publishedPrices map[string]float64,
	// newPrices map[string]float64,
	// deviationPermille int,
	auth *bind.TransactOpts,
	contractAny any,
	chainId int64,
	// compatibilityMode bool,
	source string,
	decimalsOracleValue int,
	dataChannel <-chan []byte,
	updateDoneChannel <-chan bool,
) {
	state := updaterState{
		isFirstRun:    true,
		lastPublished: make(map[string]publishedValue),
		pending:       make(map[string]publishedValue),
	}

	for {

		select {
		case data := <-dataChannel:

			switch source {
			case scraper.TWELVEDATA:
				var twelvedataResponse scraper.TwelvedataQuote
				err := json.Unmarshal(data, &twelvedataResponse)
				if err != nil {
					log.Error("Unmarshal Twelvedata response: ", err)
					continue
				}

				if twelvedataResponse.Type == scraper.NyseOpen {
					// business time.
					nyseOpen := big.NewInt(0)
					if twelvedataResponse.NYSEOpen {
						nyseOpen = utils.ScaleInt(1, decimalsOracleValue)
					}
					collect(&state, "US_Open", nyseOpen, time.Time{})

					// holiday.
					nyseHoliday := big.NewInt(0)
					if twelvedataResponse.NYSEHoliday {
						nyseHoliday = utils.ScaleInt(1, decimalsOracleValue)
					}
					collect(&state, "US_Holiday", nyseHoliday, time.Time{})
				} else {
					log.Info("got rwa data: ", twelvedataResponse)
					if twelvedataResponse.Price > 0 {
						collect(&state, twelvedataResponse.Symbol, utils.ScaleFloat(twelvedataResponse.Price, decimalsOracleValue), twelvedataResponse.Time)
					}
				}

			case scraper.XLSD:
				var xlsdQuote scraper.VToken
				err := json.Unmarshal(data, &xlsdQuote)
				if err != nil {
					log.Error("Unmarshal xlsd response: ", err)
					continue
				}
				log.Infof("got xlsd quote %s -- %v", xlsdQuote.Symbol, xlsdQuote.FairPrice)
				if xlsdQuote.FairPrice > 0 {
					var sourceTime time.Time
					if xlsdQuote.Timestamp > 0 {
						sourceTime = time.UnixMilli(xlsdQuote.Timestamp)
					}
					collect(&state, xlsdQuote.Symbol, utils.ScaleFloat(xlsdQuote.FairPrice, decimalsOracleValue), sourceTime)
				}

			case scraper.DENARIO:
				var denarioQuote scraper.DenarioQuote
				err := json.Unmarshal(data, &denarioQuote)
				if err != nil {
					log.Error("Unmarshal denario response: ", err)
					continue
				}
				log.Infof("got denario %s %s -- %v -- %s", denarioQuote.Type, denarioQuote.Key, denarioQuote.Value, denarioQuote.Time.Format(time.RFC3339))
				if denarioQuote.Value > 0 {
					collect(&state, denarioQuote.Key, utils.ScaleFloat(denarioQuote.Value, decimalsOracleValue), denarioQuote.Time)
				}

			case scraper.BITFLOW:
				var bitflowQuote scraper.BitflowQuote
				err := json.Unmarshal(data, &bitflowQuote)
				if err != nil {
					log.Error("Unmarshal bitflow response: ", err)
					continue
				}
				log.Infof("got bitflow %s -- %v -- %d pools at height %d -- %s", bitflowQuote.Key, bitflowQuote.Value, bitflowQuote.Pools, bitflowQuote.Height, bitflowQuote.Time.Format(time.RFC3339))
				if bitflowQuote.Value > 0 {
					collect(&state, bitflowQuote.Key, utils.ScaleFloat(bitflowQuote.Value, decimalsOracleValue), bitflowQuote.Time)
				}

			case scraper.BELO:

				var beloQuote scraper.BeloQuote
				err := json.Unmarshal(data, &beloQuote)
				if err != nil {
					log.Error("Unmarshal belo response: ", err)
					continue
				}
				log.Infof("got belo quote %s -- %v", beloQuote.PairCode, beloQuote.Bid)
				if beloQuote.Bid > 0 {
					collect(&state, beloQuote.PairCode, utils.ScaleFloat(beloQuote.Bid, decimalsOracleValue), time.Time{})
				}

			case scraper.PARTICULA:
				tokenRating := make(map[string]int64)
				err := json.Unmarshal(data, &tokenRating)
				if err != nil {
					log.Error("Unmarshal particula response: ", err)
					continue
				}

				log.Info("got particula token rating data: ", tokenRating)
				for key, value := range tokenRating {
					var sourceTime time.Time
					if lastRatedAt, ok := tokenRating[key[:strings.LastIndex(key, ":")]+":LastRatedAt"]; ok {
						sourceTime = time.Unix(lastRatedAt, 0)
					}
					collect(&state, key, utils.ScaleInt(value, decimalsOracleValue), sourceTime)
				}
			}

		case <-updateDoneChannel:

			if len(state.keys) == 0 {
				log.Info("OracleUpdateExecutor - no new values. Skip oracle update.")
				continue
			}

			// update oracle with collected keys and values.
			log.Infof("OracleUpdateExecutor collected %v responses. make oracle update...", len(state.values))

			switch contract := contractAny.(type) {
			case diaoraclev3.DIAOracleV3:
				err := updateOracleMultiValues(contract, auth, state.keys, state.values, time.Now().Unix(), state.isFirstRun)
				if err != nil {
					log.Errorf("updater - Failed to update Oracle: %v.", err)
				} else {
					for key, pv := range state.pending {
						state.lastPublished[key] = pv
					}
				}

			default:
				log.Errorf("DEBUG: Unknown contract type: %T", contractAny)
			}

			// reset keys and values for next update.
			state.keys = []string{}
			state.values = []*big.Int{}
			state.pending = make(map[string]publishedValue)
			state.isFirstRun = false // Mark first run as complete
		}
	}
}

// collect adds key to the next oracle update only if its value changed and its source time,
// if given, is not older than the last published one.
func collect(state *updaterState, key string, value *big.Int, sourceTime time.Time) {
	if last, ok := state.lastPublished[key]; ok {
		if value.Cmp(last.value) == 0 && sourceTime.Equal(last.sourceTime) {
			log.Infof("skip %s: value and source time unchanged", key)
			return
		}
		if !sourceTime.IsZero() && sourceTime.Before(last.sourceTime) {
			log.Infof("skip %s: source time %s older than last published %s", key, sourceTime.Format(time.RFC3339), last.sourceTime.Format(time.RFC3339))
			return
		}
		if value.Cmp(last.value) == 0 && (sourceTime.IsZero() || !sourceTime.After(last.sourceTime)) {
			log.Infof("skip %s: value unchanged and no newer source time", key)
			return
		}
	}
	state.keys = append(state.keys, key)
	state.values = append(state.values, value)
	state.pending[key] = publishedValue{value: value, sourceTime: sourceTime}
}

func updateOracleMultiValues(
	contract diaoraclev3.DIAOracleV3,
	auth *bind.TransactOpts,
	keys []string,
	values []*big.Int,
	timestamp int64,
	isFirstRun bool,
) error {

	var cValues []*big.Int
	var gasPrice *big.Int

	for _, value := range values {
		// Create compressed argument with values/timestamps
		cValue := new(big.Int).Set(value)
		cValue = cValue.Lsh(cValue, 128)
		cValue = cValue.Add(cValue, big.NewInt(timestamp))
		cValues = append(cValues, cValue)
	}

	totalItems := len(keys)

	if isFirstRun {
		if totalItems > batchSizeOracleUpdate {
			log.Infof("updater - First run: Total items: %d, processing in batches of %d", totalItems, batchSizeOracleUpdate)
		}

		for i := 0; i < totalItems; i += batchSizeOracleUpdate {
			end := i + batchSizeOracleUpdate
			if end > totalItems {
				end = totalItems
			}

			batchKeys := keys[i:end]
			batchValues := cValues[i:end]

			log.Infof("updater - Processing batch %d: items %d to %d", (i/batchSizeOracleUpdate)+1, i+1, end)

			// Write values to smart contract through single tx worker
			tx, err := enqueueSetMultipleValues(contract, auth, batchKeys, batchValues, gasPrice)
			if err != nil {
				log.Errorf("updater - Failed to update batch %d: %v", (i/batchSizeOracleUpdate)+1, err)
				return err
			}

			logTx(tx)
			log.Infof("updater - Successfully processed batch %d", (i/batchSizeOracleUpdate)+1)
		}
	} else {
		log.Infof("updater - Subsequent run: processing all %d items in single transaction", totalItems)

		tx, err := enqueueSetMultipleValues(contract, auth, keys, cValues, gasPrice)
		if err != nil {
			log.Errorf("updater - Failed to update oracle: %v", err)
			return err
		}

		logTx(tx)
		log.Infof("updater - Successfully processed all items in single transaction")
	}

	return nil
}

func enqueueSetMultipleValues(
	contract diaoraclev3.DIAOracleV3,
	auth *bind.TransactOpts,
	keys []string,
	values []*big.Int,
	gasPrice *big.Int,
) (*types.Transaction, error) {
	startTxWorker()

	resultCh := make(chan txWriteResult, 1)

	keysCopy := append([]string(nil), keys...)
	valuesCopy := make([]*big.Int, 0, len(values))
	for _, v := range values {
		if v == nil {
			valuesCopy = append(valuesCopy, nil)
			continue
		}
		valuesCopy = append(valuesCopy, new(big.Int).Set(v))
	}

	txWorkerCh <- txWriteRequest{
		contract: contract,
		opts:     cloneTransactOpts(auth, gasPrice),
		keys:     keysCopy,
		values:   valuesCopy,
		resultCh: resultCh,
	}

	result := <-resultCh
	return result.tx, result.err
}

func startTxWorker() {
	txWorkerOnce.Do(func() {
		txWorkerCh = make(chan txWriteRequest, 256)

		go func() {
			for req := range txWorkerCh {
				tx, err := req.contract.SetMultipleValues(req.opts, req.keys, req.values)
				req.resultCh <- txWriteResult{tx: tx, err: err}
				close(req.resultCh)
			}
		}()
	})
}

func cloneTransactOpts(auth *bind.TransactOpts, gasPrice *big.Int) *bind.TransactOpts {
	if auth == nil {
		return &bind.TransactOpts{GasPrice: gasPrice}
	}

	return &bind.TransactOpts{
		From:      auth.From,
		Nonce:     auth.Nonce,
		Signer:    auth.Signer,
		Value:     auth.Value,
		GasPrice:  gasPrice,
		GasFeeCap: auth.GasFeeCap,
		GasTipCap: auth.GasTipCap,
		GasLimit:  auth.GasLimit,
		Context:   auth.Context,
		NoSend:    auth.NoSend,
	}
}

func logTx(tx *types.Transaction) {
	log.Infof("updater - Gas price: %d.", tx.GasPrice())
	// log.Printf("Data: %x\n", tx.Data())
	log.Infof("updater - Nonce: %d.", tx.Nonce())
	log.Infof("updater - Tx To: %s.", tx.To().String())
	log.Infof("updater - Tx Hash: 0x%x.", tx.Hash())
}
