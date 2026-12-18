package provider

import (
	"context"
	"fmt"
	"math/big"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Salvionied/apollo/v2/backend"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const (
	parameterEpochMethod = "queryLedgerState/epoch"
	parameterCacheTTL    = 45 * time.Second
	parameterLoadTimeout = 30 * time.Second
)

type parameterSource struct {
	owner *Client
	url   string
	http  *http.Client
	ws    *socketPool
}

type parameterCache struct {
	mu      sync.Mutex
	source  parameterSource
	current *cachedParameters
	pending *parameterLoad
}

type parameterLoad struct {
	done  chan struct{}
	value *cachedParameters
	err   error
}

type cachedParameters struct {
	epoch   uint64
	expires time.Time
	params  backend.ProtocolParameters
	prices  common.ExUnitPrice
}

func (cache *parameterCache) lookup(ctx context.Context, c *Client) (*cachedParameters, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	source := parameterSource{owner: c, url: c.OgmiosURL, http: c.HTTP, ws: c.ws}
	cache.mu.Lock()
	if cache.source != source {
		cache.source = source
		cache.current, cache.pending = nil, nil
	}
	load := cache.pending
	if load == nil {
		load = &parameterLoad{done: make(chan struct{})}
		cache.pending = load
		upstream := &Client{OgmiosURL: source.url, KoiosURL: c.KoiosURL, HTTP: source.http, ws: source.ws}
		go cache.load(ctx, upstream, load, cache.current)
	}
	cache.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-load.done:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if load.err != nil {
		observe.Fail(ctx)
	}
	return load.value, load.err
}

func (cache *parameterCache) load(ctx context.Context, c *Client, load *parameterLoad, prior *cachedParameters) {
	// One caller can leave without ending a read for the other callers.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), parameterLoadTimeout)
	defer cancel()
	value, err := readCurrentParameters(ctx, c, prior)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		value = nil
	}

	cache.mu.Lock()
	if cache.pending == load {
		cache.current, cache.pending = value, nil
	} else if err == nil {
		value, err = nil, fmt.Errorf("%s: source changed while reading protocol parameters", ogmiosOperation(parameterEpochMethod))
	}
	load.value, load.err = value, err
	close(load.done)
	cache.mu.Unlock()
}

// A hit uses the load's first epoch read. On a miss, callers that join
// during the refresh share the final epoch read.
func readCurrentParameters(ctx context.Context, c *Client, prior *cachedParameters) (*cachedParameters, error) {
	epoch, err := rpc[uint64](ctx, c, parameterEpochMethod, nil)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if prior != nil && epoch == prior.epoch && now.Before(prior.expires) {
		return prior, nil
	}
	p, prices, err := c.readBuildParameters(ctx)
	if err != nil {
		return nil, err
	}
	verified, err := rpc[uint64](ctx, c, parameterEpochMethod, nil)
	if err != nil {
		return nil, err
	}
	if verified != epoch {
		return nil, fmt.Errorf("%s: epoch changed while reading protocol parameters", ogmiosOperation(parameterEpochMethod))
	}
	return &cachedParameters{epoch: epoch, expires: now.Add(parameterCacheTTL), params: p, prices: prices}, nil
}

func (snapshot *cachedParameters) copy() (backend.ProtocolParameters, common.ExUnitPrice) {
	// Do not share mutable cost model slices or rational numbers with a caller.
	p, prices := snapshot.params, snapshot.prices
	p.CostModels = make(map[string][]int64, len(snapshot.params.CostModels))
	for name, model := range snapshot.params.CostModels {
		p.CostModels[name] = slices.Clone(model)
	}
	p.MinFeeRefScriptCostPerByteRational = copyParameterRat(p.MinFeeRefScriptCostPerByteRational)
	p.MinFeeReferenceScriptsMultiplierRational = copyParameterRat(p.MinFeeReferenceScriptsMultiplierRational)
	prices.MemPrice = &cbor.Rat{Rat: new(big.Rat).Set(prices.MemPrice.Rat)}
	prices.StepPrice = &cbor.Rat{Rat: new(big.Rat).Set(prices.StepPrice.Rat)}
	return p, prices
}

func copyParameterRat(r *big.Rat) *big.Rat {
	if r == nil {
		return nil
	}
	return new(big.Rat).Set(r)
}
