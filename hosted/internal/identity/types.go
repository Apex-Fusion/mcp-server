// Package identity reads and checks Vector identity registry records.
package identity

import "github.com/blinklabs-io/gouroboros/ledger/common"

type Signer struct {
	Type, Hash string
}

type Hold struct {
	By                   Signer
	Reason, Since, Until int64
}

type Status struct {
	Type        string
	Holds       []Hold
	By          Signer
	Reason, At  int64
	InvalidFrom *int64
	Successor   string
}

type Lineage struct {
	Type, Parent       string
	ParentEpoch, Depth int64
}

type PendingRecovery struct {
	NewController  string
	EffectiveAfter int64
}

type Party struct {
	Role         string
	Signer       Signer
	Organisation *string
	NotBefore    int64
	NotAfter     *int64
	Rights       int64
	RemovalAfter *int64
}

type Key struct {
	KeyType, Key string
	Purposes     int64
	Pop          *string
}

// Record keeps every byte string in hex, including fields that normally hold UTF-8 text.
type Record struct {
	Controller                             string
	Keys                                   []Key
	Parties                                []Party
	GuardianThreshold                      int64
	PendingRecovery                        *PendingRecovery
	Lineage                                Lineage
	SubagentEpoch                          int64
	Name, Description, Framework, Endpoint string
	Capabilities                           []string
	CreatedAt                              int64
	Status                                 Status
}

type Entry struct {
	ID     string
	UTxO   common.Utxo
	Record Record
}

// LegacyRecord holds the fields of a legacy registry datum that adoption reads.
// Owner.Type is VerificationKey or Script, the two legacy credential constructors.
type LegacyRecord struct {
	Owner                                  Signer
	Name, Description, Framework, Endpoint string
	Capabilities                           []string
}
