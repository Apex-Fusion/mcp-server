package jury

import (
	"fmt"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
)

const (
	mintRegister uint = iota
	mintOpen
	mintBurn
)

const (
	jurorCommit uint = iota
	jurorReveal
	jurorClaim
	jurorSlash
	jurorRequestExit
	jurorExit
	jurorTopUp
)

const (
	caseCommit uint = iota
	caseReveal
	caseFinalize
	caseClaim
	caseClose
)

type juryMint struct {
	action uint
	seed   string
}

func (r juryMint) datum() (common.Datum, error) {
	var c codec
	var v p.Data
	switch r.action {
	case mintRegister, mintOpen:
		v = p.Constr(r.action, c.refData(r.seed, "mint.seed"))
	case mintBurn:
		v = p.Constr(r.action)
	default:
		return common.Datum{}, fmt.Errorf("mint: unknown constructor %d", r.action)
	}
	return c.datum(v)
}

func decodeJuryMint(raw []byte) (juryMint, error) {
	v, err := decodeData(raw)
	if err != nil {
		return juryMint{}, err
	}
	var c codec
	r := juryMint{action: c.tag(v, "mint", 3)}
	if r.action == mintBurn {
		c.fields(v, "mint", r.action, 0)
	} else if f := c.fields(v, "mint", r.action, 1); f != nil {
		r.seed = c.ref(f[0], "mint.seed")
	}
	return r, c.err
}

type jurySpend struct {
	onCase                      bool
	action                      uint
	token, commit, salt, record string
	vote                        Vote
}

func (r jurySpend) datum() (common.Datum, error) {
	var c codec
	var side uint
	var action p.Data
	if !r.onCase {
		switch r.action {
		case jurorCommit, jurorReveal, jurorClaim, jurorSlash:
			action = p.Constr(r.action, c.bytes(r.token, "case", 32))
		case jurorRequestExit, jurorExit, jurorTopUp:
			action = p.Constr(r.action)
		default:
			return common.Datum{}, fmt.Errorf("spend: unknown juror action %d", r.action)
		}
	} else {
		side = 1
		switch r.action {
		case caseCommit:
			action = p.Constr(r.action, c.bytes(r.token, "juror", 32), c.bytes(r.commit, "commit", 32))
		case caseReveal:
			action = p.Constr(r.action, c.bytes(r.token, "juror", 32), c.voteData(r.vote, "vote"), c.bytes(r.salt, "salt", 32), c.bytes(r.record, "record_hash", 32))
		case caseFinalize:
			action = p.Constr(r.action, c.voteData(r.vote, "result"))
		case caseClaim:
			action = p.Constr(r.action, c.bytes(r.token, "juror", 32))
		case caseClose:
			action = p.Constr(r.action)
		default:
			return common.Datum{}, fmt.Errorf("spend: unknown case action %d", r.action)
		}
	}
	return c.datum(p.Constr(side, action))
}

func decodeJurySpend(raw []byte) (jurySpend, error) {
	v, err := decodeData(raw)
	if err != nil {
		return jurySpend{}, err
	}
	var c codec
	side := c.tag(v, "spend", 2)
	f := c.fields(v, "spend", side, 1)
	if f == nil {
		return jurySpend{}, c.err
	}
	const q = "spend.action"
	r := jurySpend{onCase: side == 1}
	a := f[0]
	if !r.onCase {
		r.action = c.tag(a, q, jurorTopUp+1)
		if r.action >= jurorRequestExit {
			c.fields(a, q, r.action, 0)
		} else if f := c.fields(a, q, r.action, 1); f != nil {
			r.token = c.hex(f[0], q+".case", 32)
		}
		return r, c.err
	}
	r.action = c.tag(a, q, caseClose+1)
	fields := [...]int{2, 4, 1, 1, 0}
	if f := c.fields(a, q, r.action, fields[r.action]); f != nil {
		switch r.action {
		case caseCommit:
			r.token, r.commit = c.hex(f[0], q+".juror", 32), c.hex(f[1], q+".commit", 32)
		case caseReveal:
			r.token, r.vote = c.hex(f[0], q+".juror", 32), c.vote(f[1], q+".vote")
			r.salt, r.record = c.hex(f[2], q+".salt", 32), c.hex(f[3], q+".record_hash", 32)
		case caseFinalize:
			r.vote = c.vote(f[0], q+".result")
		case caseClaim:
			r.token = c.hex(f[0], q+".juror", 32)
		}
	}
	return r, c.err
}
