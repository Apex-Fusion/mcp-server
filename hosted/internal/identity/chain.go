package identity

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

// ReadRefusal is a record or lineage refusal, not a chain-provider failure.
type ReadRefusal struct {
	message string
	cause   error
}

func (e *ReadRefusal) Error() string {
	if e.cause != nil {
		return e.message + ": " + e.cause.Error()
	}
	return e.message
}

func (e *ReadRefusal) Unwrap() error { return e.cause }

// Find reads the authentic unspent output of id. A tombstone is still a record.
// Koios can suggest the output reference, but only the node can confirm it.
func Find(ctx context.Context, c *provider.Client, d *deployment.Deployment, id string) (*Entry, error) {
	if d == nil {
		return nil, errors.New(deployment.NotConfigured)
	}
	if _, ok := idBytes(id); !ok {
		return nil, &ReadRefusal{message: fmt.Sprintf("%q is not an identifier (64 lowercase hex characters).", id)}
	}
	u, err := ledger.FindToken(ctx, c, d.IdentityAddress, d.IdentityHash, id)
	if err != nil || u == nil {
		return nil, err
	}
	datum := u.Output.Datum()
	if datum == nil {
		return nil, &ReadRefusal{message: fmt.Sprintf("The record of did:vector:%s (%s) has no inline datum.", id, ledger.Ref(*u))}
	}
	// The node provider has already checked the CBOR and decoded the inline datum.
	r, err := decodeRecord(datum.Data)
	if err != nil {
		return nil, &ReadRefusal{message: fmt.Sprintf("The record of did:vector:%s (%s) does not decode", id, ledger.Ref(*u)), cause: err}
	}
	return &Entry{ID: id, UTxO: *u, Record: r}, nil
}

func Require(ctx context.Context, c *provider.Client, d *deployment.Deployment, id, what string) (Entry, error) {
	entry, err := Find(ctx, c, d, id)
	if err != nil {
		return Entry{}, err
	}
	if entry == nil {
		if what == "" {
			what = "record"
		}
		return Entry{}, &ReadRefusal{message: fmt.Sprintf("No %s for did:vector:%s in the identity registry: the identifier is not registered (or the record is not confirmed yet).", what, id)}
	}
	return *entry, nil
}

// Ancestors reads each parent in order, with the root last.
func Ancestors(ctx context.Context, c *provider.Client, d *deployment.Deployment, r Record) ([]Entry, error) {
	return appendAncestors(ctx, c, d, nil, r)
}

func appendAncestors(ctx context.Context, c *provider.Client, d *deployment.Deployment, entries []Entry, r Record) ([]Entry, error) {
	for left := MaxDepth; r.Lineage.Type == "Subagent"; left-- {
		if left == 0 {
			return nil, &ReadRefusal{message: fmt.Sprintf("The lineage is deeper than %d levels.", MaxDepth)}
		}
		parent, err := Require(ctx, c, d, r.Lineage.Parent, "parent record")
		if err != nil {
			return nil, err
		}
		entries = append(entries, parent)
		r = parent.Record
	}
	return entries, nil
}

func WithAncestors(ctx context.Context, c *provider.Client, d *deployment.Deployment, id, what string) ([]Entry, error) {
	entry, err := Require(ctx, c, d, id, what)
	if err != nil {
		return nil, err
	}
	return appendAncestors(ctx, c, d, []Entry{entry}, entry.Record)
}

func ByID(entries []Entry) map[string]Record {
	records := make(map[string]Record, len(entries))
	for _, entry := range entries {
		records[entry.ID] = entry.Record
	}
	return records
}

var configName, _ = hex.DecodeString(deployment.ConfigTokenName)

// Config reads the sealed configuration at the exact holder address. The
// authentic token is the one identity-config token of this deployment's seal.
func Config(ctx context.Context, c *provider.Client, d *deployment.Deployment) (common.Utxo, string, error) {
	if d == nil {
		return common.Utxo{}, "", errors.New(deployment.NotConfigured)
	}
	var policy common.Blake2b224
	if err := policy.UnmarshalText([]byte(d.ConfigSealHash)); err != nil {
		return common.Utxo{}, "", err
	}
	outputs, err := c.UTxOs(ctx, d.ConfigHolderAddress)
	if err != nil {
		return common.Utxo{}, "", err
	}
	for _, u := range outputs {
		assets := u.Output.Assets()
		if assets == nil || u.Output.Address().String() != d.ConfigHolderAddress {
			continue
		}
		q := assets.Asset(policy, configName)
		if q == nil || !q.IsInt64() || q.Int64() != 1 {
			continue
		}
		if datum := u.Output.Datum(); datum != nil {
			if hash, err := p.Hex(datum.Data, 28); err == nil {
				return u, hash, nil
			}
		}
		return common.Utxo{}, "", fmt.Errorf("The configuration record %s has no 28-byte Module-1 hash as its inline datum.", ledger.Ref(u))
	}
	return common.Utxo{}, "", fmt.Errorf("The identity registry has no configuration record yet (no configuration token at %s): Module-1 cannot be a party before the seal (Part 2 Section 3.8).", d.ConfigHolderAddress)
}
