package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type parameterReply struct {
	method string
	result string
	err    error
	wait   <-chan struct{}
}

func epochReply(result string) parameterReply {
	return parameterReply{method: "queryLedgerState/epoch", result: result}
}

func protocolReply(fee int64) parameterReply {
	return parameterReply{method: "queryLedgerState/protocolParameters", result: fmt.Sprintf(`{
		"minFeeCoefficient":45,"minFeeConstant":%d,"maxTransactionSize":{"bytes":16384},"maxValueSize":{"bytes":5000},
		"stakeCredentialDeposit":500000000,"stakePoolDeposit":5000000000000,
		"scriptExecutionPrices":{"memory":"577/10000","cpu":"721/10000000"},
		"maxExecutionUnitsPerTransaction":{"memory":16000000,"cpu":10000000000},
		"minUtxoDepositCoefficient":4310,"collateralPercentage":150,"maxCollateralInputs":3,
		"minFeeReferenceScripts":{"base":"125/8","range":25600,"multiplier":"6/5"},
		"plutusCostModels":{"plutus:v3":[-900]},"version":{"major":10,"minor":0}}`, fee)}
}

func parameterCacheClient(t *testing.T, script ...parameterReply) *Client {
	t.Helper()
	var calls atomic.Int32
	t.Cleanup(func() {
		if got := int(calls.Load()); got != len(script) {
			t.Errorf("RPC calls = %d, want %d", got, len(script))
		}
	})
	return &Client{OgmiosURL: "https://node.invalid", parameters: &parameterCache{},
		HTTP: &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			var rpc rpcRequest
			if err := json.NewDecoder(req.Body).Decode(&rpc); err != nil {
				return nil, err
			}
			i := int(calls.Add(1) - 1)
			if i >= len(script) || rpc.Method != script[i].method {
				t.Errorf("unexpected RPC %d: %s", i+1, rpc.Method)
				return nil, errors.New("unexpected RPC")
			}
			step := script[i]
			if step.wait != nil {
				select {
				case <-step.wait:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
			}
			if step.err != nil {
				return nil, step.err
			}
			return reply(http.StatusOK, `{"result":`+step.result+`}`), nil
		})}}
}

func assertParameterFee(t *testing.T, c *Client, want int64) {
	t.Helper()
	p, err := c.Parameters(t.Context())
	if err != nil || p.MinFeeConstant != want {
		t.Fatalf("fee = %d, err = %v; want %d", p.MinFeeConstant, err, want)
	}
}

func TestParameterCacheTracksEpochAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := parameterCacheClient(t,
			epochReply("1"), protocolReply(45), epochReply("1"),
			epochReply("1"),
			epochReply("2"), protocolReply(46), epochReply("2"),
			epochReply("1"), protocolReply(47), epochReply("1"),
			epochReply("1"), protocolReply(48), epochReply("1"),
		)
		p, prices, err := c.BuildParameters(t.Context())
		if err != nil || p.MinFeeConstant != 45 {
			t.Fatalf("first fee = %d, err = %v", p.MinFeeConstant, err)
		}
		p.CostModels["PlutusV3"][0] = 100
		delete(p.CostModels, "PlutusV3")
		p.MinFeeRefScriptCostPerByteRational.SetInt64(100)
		p.MinFeeReferenceScriptsMultiplierRational.SetInt64(100)
		prices.MemPrice.SetInt64(100)
		prices.StepPrice.SetInt64(100)

		p, prices, err = c.BuildParameters(t.Context())
		if err != nil || p.MinFeeConstant != 45 {
			t.Fatalf("cached fee = %d, err = %v", p.MinFeeConstant, err)
		}
		if model := p.CostModels["PlutusV3"]; len(model) != 1 || model[0] != -900 {
			t.Fatalf("cached model changed: %v", model)
		}
		if p.RefScriptFeePerByteRational().RatString() != "125/8" || p.RefScriptMultiplierRational().RatString() != "6/5" ||
			prices.MemPrice.RatString() != "577/10000" || prices.StepPrice.RatString() != "721/10000000" {
			t.Fatal("cached prices changed")
		}
		assertParameterFee(t, c, 46)
		assertParameterFee(t, c, 47)
		time.Sleep(parameterCacheTTL)
		assertParameterFee(t, c, 48)
	})
}

func TestParameterCacheRefusesUnverifiedRefresh(t *testing.T) {
	failedEpoch := epochReply("")
	failedEpoch.err = io.ErrUnexpectedEOF
	c := parameterCacheClient(t,
		epochReply("3"), protocolReply(45), epochReply("3"),
		failedEpoch,
		epochReply("4"), protocolReply(46), epochReply("null"),
		epochReply("4"), protocolReply(47), epochReply("3"),
		epochReply("3"), parameterReply{method: "queryLedgerState/protocolParameters", result: `{}`},
		epochReply("3"), protocolReply(48), epochReply("3"),
	)
	assertParameterFee(t, c, 45)
	for i, want := range []error{io.ErrUnexpectedEOF, nil, nil, nil} {
		p, err := c.Parameters(t.Context())
		if err == nil || p.MinFeeConstant != 0 || (want != nil && !errors.Is(err, want)) {
			t.Fatalf("failure %d: fee = %d, err = %v", i+1, p.MinFeeConstant, err)
		}
	}
	assertParameterFee(t, c, 48)
}

func TestParameterCacheCoalescesRefreshAfterCallerCancels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		refresh := protocolReply(45)
		refresh.wait = gate
		c := parameterCacheClient(t, epochReply("1"), refresh, epochReply("1"))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		first := make(chan error, 1)
		go func() {
			_, _, err := c.BuildParameters(ctx)
			first <- err
		}()
		synctest.Wait()

		second := make(chan error, 1)
		go func() {
			p, err := c.Parameters(t.Context())
			if err == nil && p.MinFeeConstant != 45 {
				err = fmt.Errorf("fee = %d, want 45", p.MinFeeConstant)
			}
			second <- err
		}()
		synctest.Wait()
		cancel()
		err := <-first
		close(gate)
		if !errors.Is(err, context.Canceled) {
			t.Errorf("first caller: got %v, want cancellation", err)
		}
		if err := <-second; err != nil {
			t.Fatal(err)
		}
	})
}

func TestParameterCacheRejectsLateResultFromAnotherSource(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		refresh := protocolReply(45)
		refresh.wait = gate
		old := parameterCacheClient(t, epochReply("1"), refresh, epochReply("1"))
		current := parameterCacheClient(t, epochReply("1"), protocolReply(46), epochReply("1"), epochReply("1"))
		current.parameters = old.parameters
		first := make(chan error, 1)
		go func() {
			_, err := old.Parameters(t.Context())
			first <- err
		}()
		synctest.Wait()

		p, err := current.Parameters(t.Context())
		close(gate)
		if err != nil || p.MinFeeConstant != 46 {
			t.Errorf("new source: fee = %d, err = %v", p.MinFeeConstant, err)
		}
		if err := <-first; err == nil {
			t.Error("old source returned a result after a different source populated the cache")
		}
		assertParameterFee(t, current, 46)
	})
}
