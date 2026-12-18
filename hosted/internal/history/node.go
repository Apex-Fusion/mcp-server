package history

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"golang.org/x/sync/errgroup"
)

const (
	minAgeMS        = 10 * 60 * 1000
	maxNodeTipAgeMS = 10 * 60 * 1000
	maxGatewayLag   = 30
	nodeReadTimeout = 10 * time.Second
	maxSafeInteger  = 1<<53 - 1
	slotLengthMS    = 1000
)

type nodeTip struct {
	height *int64
	timeMS int64
	why    string
}

type nodeReader struct {
	client *provider.Client
	start  atomic.Pointer[int64]
}

// Cache only a successful chain clock, and only for this provider.
func (n *nodeReader) systemStart(ctx context.Context) (int64, error) {
	if start := n.start.Load(); start != nil {
		return *start, nil
	}
	start, err := n.client.SystemStart(ctx)
	if err == nil && !n.start.CompareAndSwap(nil, &start) {
		return *n.start.Load(), nil
	}
	return start, err
}

func (n *nodeReader) read(ctx context.Context) nodeTip {
	if n.client == nil {
		return nodeTip{why: "the server has no chain provider for it"}
	}
	ctx, cancel := context.WithTimeout(ctx, nodeReadTimeout)
	defer cancel()
	group, ctx := errgroup.WithContext(ctx)
	var height, slot, start int64
	group.Go(func() error {
		var value any
		if err := n.client.RPC(ctx, "queryNetwork/blockHeight", nil, &value); err != nil {
			return err
		}
		v, ok := wholeNumber(value)
		if !ok {
			return errors.New("invalid block height")
		}
		height = v
		return nil
	})
	group.Go(func() error {
		var tip map[string]any
		if err := n.client.RPC(ctx, "queryNetwork/tip", nil, &tip); err != nil {
			return err
		}
		hash, _ := tip["id"].(string)
		v, ok := wholeNumber(tip["slot"])
		if !ok || v == 0 || hash == "" {
			return errors.New("invalid network tip")
		}
		slot = v
		return nil
	})
	group.Go(func() error {
		v, err := n.systemStart(ctx)
		start = v
		return err
	})
	if group.Wait() != nil {
		return nodeTip{why: "the read of the node failed or took too long"}
	}
	if slot > (maxSafeInteger-start)/slotLengthMS || start+slot*slotLengthMS <= 0 {
		return nodeTip{why: "the node gave a tip time that is not a time"}
	}
	return nodeTip{height: &height, timeMS: start + slot*slotLengthMS}
}

func wholeNumber(value any) (int64, bool) {
	n, ok := value.(float64)
	if !ok || n < 0 || n > maxSafeInteger || n != math.Trunc(n) {
		return 0, false
	}
	return int64(n), true
}

func gatewayTipOf(meta map[string]any) *int64 {
	ledger, _ := meta["vectorLedger"].(map[string]any)
	height, heightOK := wholeNumber(ledger["blockHeight"])
	confirmations, confirmationsOK := wholeNumber(ledger["confirmations"])
	tip := height + confirmations
	if !heightOK || !confirmationsOK || tip > maxSafeInteger {
		return nil
	}
	return &tip
}
