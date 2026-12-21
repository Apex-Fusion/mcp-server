package tx

import (
	"encoding/hex"
	"math/big"

	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/conway"
)

func wrappedCBOR(raw []byte) []byte {
	c := cursor{raw: raw}
	h, ok := c.head()
	if !ok || h.major != tagMajor || h.arg != cborTag {
		return nil
	}
	payload, ok := c.byteString(len(raw))
	if !ok || c.pos != len(raw) {
		return nil
	}
	return payload
}

func validDatum(raw []byte) bool {
	var datum common.Datum
	return len(raw) != 0 && datum.UnmarshalCBOR(raw) == nil
}

func validDatumOption(raw []byte) bool {
	var fields [2][]byte
	if n, ok := tuple(raw, fields[:]); !ok || n != 2 {
		return false
	}
	kind, ok := unsigned(fields[0])
	if !ok {
		return false
	}
	switch kind {
	case 0:
		_, ok := bytesOf(fields[1], 32)
		return ok
	case 1:
		return validDatum(wrappedCBOR(fields[1]))
	default:
		return false
	}
}

func validScriptRef(raw []byte) bool {
	var fields [2][]byte
	if n, ok := tuple(wrappedCBOR(raw), fields[:]); !ok || n != 2 {
		return false
	}
	kind, ok := unsigned(fields[0])
	if !ok || kind > 3 {
		return false
	}
	if kind == 0 {
		return validNativeScript(fields[1])
	}
	return isByteString(fields[1])
}

func isByteString(raw []byte) bool { return len(raw) != 0 && raw[0]>>5 == bytesMajor }

func validNativeScript(raw []byte) bool {
	c := cursor{raw: raw}
	return readNativeScript(&c) && c.pos == len(raw)
}

// The Conway ledger library accepts signed thresholds. CML native scripts
// use unsigned thresholds and slots, so read those fields as plain uints.
func readNativeScript(c *cursor) bool {
	fields, ok := c.sequence(arrayMajor)
	if !ok || !fields.next(c) {
		return false
	}
	kind, ok := c.unsigned()
	if !ok || kind > 5 || !fields.next(c) {
		return false
	}
	switch kind {
	case 0:
		key, ok := c.byteString(28)
		if !ok || len(key) != 28 {
			return false
		}
	case 4, 5:
		if _, ok := c.unsigned(); !ok {
			return false
		}
	default:
		if kind == 3 {
			if _, ok := c.unsigned(); !ok || !fields.next(c) {
				return false
			}
		}
		scripts, ok := c.sequence(arrayMajor)
		if !ok {
			return false
		}
		for scripts.next(c) {
			if !readNativeScript(c) {
				return false
			}
		}
	}
	return !fields.next(c)
}

func validWitnessField(kind int, raw []byte) bool {
	if kind == 5 {
		return validRedeemers(raw)
	}
	c := cursor{raw: raw}
	set, ok := c.set()
	if !ok || set.empty(&c) {
		return false
	}
	for set.next(&c) {
		item := c.item()
		if item == nil {
			return false
		}
		switch kind {
		case 1:
			ok = validNativeScript(item)
		case 2:
			var bootstrap common.BootstrapWitness
			ok = item[0]>>5 == arrayMajor && bootstrap.UnmarshalCBOR(item) == nil
		case 3, 6, 7:
			ok = isByteString(item)
		case 4:
			ok = validDatum(item)
		}
		if !ok {
			return false
		}
	}
	return c.pos == len(raw)
}

func validRedeemers(raw []byte) bool {
	c := cursor{raw: raw}
	modern := c.peek()>>5 == mapMajor
	major := byte(arrayMajor)
	if modern {
		major = mapMajor
	}
	items, ok := c.sequence(major)
	if !ok || items.empty(&c) {
		return false
	}
	// Only the map must have unique keys. The legacy list keeps every entry.
	var seen map[[2]uint64]struct{}
	if modern {
		seen = make(map[[2]uint64]struct{})
	}
	for items.next(&c) {
		var fields [4][]byte // [tag, index, data, ex-units]
		if modern {
			nKey, okKey := tuple(c.item(), fields[:2])
			nVal, okVal := tuple(c.item(), fields[2:])
			if !okKey || nKey != 2 || !okVal || nVal != 2 {
				return false
			}
		} else if n, ok := tuple(c.item(), fields[:]); !ok || n != 4 {
			return false
		}
		tag, tagOK := unsigned(fields[0])
		index, indexOK := unsigned(fields[1])
		if !tagOK || tag > uint64(common.RedeemerTagProposing) || !indexOK ||
			modern && !addUnique(seen, [2]uint64{tag, index}) || !validDatum(fields[2]) {
			return false
		}
		var units [2][]byte
		if n, ok := tuple(fields[3], units[:]); !ok || n != 2 {
			return false
		}
		for _, u := range units {
			if _, ok := unsigned(u); !ok {
				return false
			}
		}
	}
	return c.pos == len(raw)
}

func validAuxiliaryData(raw []byte) bool {
	if raw[0]>>5 == tagMajor {
		c := cursor{raw: raw}
		h, ok := c.head()
		var fields [5]span
		if !ok || h.arg != 259 {
			return false
		}
		if _, ok := readRecord(raw[c.pos:], fields[:]); !ok {
			return false
		}
	}
	aux, err := common.DecodeAuxiliaryDataForEra(raw, common.AuxiliaryDataEraConway)
	if err != nil {
		return false
	}
	scripts, err := aux.NativeScripts()
	if err != nil {
		return false
	}
	for _, script := range scripts {
		if !validNativeScript(script.Cbor()) {
			return false
		}
	}
	metadata, err := aux.Metadata()
	if err != nil || metadata == nil {
		return err == nil
	}
	labels, ok := metadata.(common.MetaMap)
	if !ok {
		return false
	}
	seen := make(map[uint64]struct{})
	for _, pair := range labels.Pairs {
		key, ok := unsigned(pair.Key.Cbor())
		if !ok || !addUnique(seen, key) {
			return false
		}
	}
	return true
}

func (t *Transaction) readCertificates(raw []byte) bool {
	c := cursor{raw: raw}
	set, ok := c.set()
	if !ok || set.empty(&c) {
		return false
	}
	var coin big.Int
	for set.next(&c) {
		item := c.item()
		var fields [10][]byte
		n, ok := tuple(item, fields[:])
		if !ok || n < 2 {
			return false
		}
		id, ok := unsigned(fields[0])
		if !ok || id > uint64(common.CertificateTypeUpdateDrep) {
			return false
		}
		kind := common.CertificateType(id)
		switch kind {
		case common.CertificateTypeGenesisKeyDelegation, common.CertificateTypeMoveInstantaneousRewards:
			return false // Removed in Conway.
		case common.CertificateTypeStakeDeregistration, common.CertificateTypeDeregistration, common.CertificateTypeDeregistrationDrep:
			refund := Refund{Implicit: kind == common.CertificateTypeStakeDeregistration}
			if refund.Implicit {
				if n != 2 {
					return false
				}
			} else {
				if n != 3 {
					return false
				}
				if refund.Lovelace, ok = unsigned(fields[2]); !ok {
					return false
				}
			}
			credKind, hash, ok := credential(fields[1])
			if !ok {
				return false
			}
			if credKind == common.CredentialTypeAddrKeyHash {
				refund.KeyHash = hex.EncodeToString(hash)
				t.Refunds = append(t.Refunds, refund)
			}
		default:
			deposit, ok := certificateDeposit(kind, fields[:n])
			var cert common.CertificateWrapper
			if !ok || cert.UnmarshalCBOR(item) != nil {
				return false
			}
			if deposit != 0 {
				t.Deposits.Add(&t.Deposits, coin.SetUint64(deposit))
			}
			if kind == common.CertificateTypeStakeRegistration || kind == common.CertificateTypePoolRegistration {
				t.UnknownDeposit = true
			}
		}
	}
	return c.pos == len(raw)
}

func credential(raw []byte) (uint64, []byte, bool) {
	var fields [2][]byte
	if n, ok := tuple(raw, fields[:]); !ok || n != 2 {
		return 0, nil, false
	}
	kind, kindOK := unsigned(fields[0])
	hash, hashOK := bytesOf(fields[1], 28)
	return kind, hash, kindOK && kind <= common.CredentialTypeScriptHash && hashOK
}

// certificateDeposit checks wire types that the ledger decoder can coerce.
// It returns only an explicit deposit, not the amount of a refund or pledge.
func certificateDeposit(kind common.CertificateType, fields [][]byte) (uint64, bool) {
	anchor, amount := -1, -1
	switch kind {
	case common.CertificateTypeRegistration, common.CertificateTypePoolRetirement:
		amount = 2
	case common.CertificateTypeStakeRegistrationDelegation, common.CertificateTypeVoteRegistrationDelegation:
		amount = 3
	case common.CertificateTypeStakeVoteRegistrationDelegation:
		amount = 4
	case common.CertificateTypeResignCommitteeCold, common.CertificateTypeUpdateDrep:
		anchor = 2
	case common.CertificateTypeRegistrationDrep:
		anchor, amount = 3, 2
	case common.CertificateTypePoolRegistration:
		// The ledger decoder permits null slices. The owner set and relay list
		// must be present, but the relay fields and metadata can be optional.
		if len(fields) != 10 || !validKeyHashSet(fields[7], true) || fields[8][0]>>5 != arrayMajor {
			return 0, false
		}
		_, pledgeOK := unsigned(fields[3])
		_, costOK := unsigned(fields[4])
		return 0, pledgeOK && costOK && (isNull(fields[9]) || nullFree(fields[9]))
	}
	if amount >= len(fields) {
		return 0, false
	}
	var deposit uint64
	for i, field := range fields[1:] {
		switch i + 1 {
		case amount:
			value, ok := unsigned(field)
			if !ok {
				return 0, false
			}
			if kind != common.CertificateTypePoolRetirement {
				deposit = value
			}
		case anchor:
			if !isNull(field) && !validAnchor(field) {
				return 0, false
			}
		default:
			if !nullFree(field) {
				return 0, false
			}
		}
	}
	return deposit, true
}

func nullFree(raw []byte) bool {
	c := cursor{raw: raw}
	return c.walk(0, false, nil) == nil && c.pos == len(raw)
}

func validAnchor(raw []byte) bool {
	var fields [2][]byte
	if n, ok := tuple(raw, fields[:]); !ok || n != 2 || fields[0][0]>>5 != textMajor {
		return false
	}
	c := cursor{raw: fields[0]}
	h, _ := c.head()
	_, urlOK := c.readString(h, 128, false)
	_, hashOK := bytesOf(fields[1], 32)
	return urlOK && hashOK
}

func validVotes(raw []byte) bool {
	c := cursor{raw: raw}
	voters, ok := c.sequence(mapMajor)
	if !ok {
		return false
	}
	for voters.next(&c) {
		var voter [2][]byte
		if n, ok := tuple(c.item(), voter[:]); !ok || n != 2 {
			return false
		}
		if kind, ok := unsigned(voter[0]); !ok || kind > uint64(common.VoterTypeStakingPoolKeyHash) {
			return false
		}
		if _, ok := bytesOf(voter[1], 28); !ok {
			return false
		}
		actions, ok := c.sequence(mapMajor)
		if !ok {
			return false
		}
		for actions.next(&c) {
			var actionID [2][]byte
			if n, ok := tuple(c.item(), actionID[:]); !ok || n != 2 {
				return false
			}
			if _, ok := bytesOf(actionID[0], 32); !ok {
				return false
			}
			if _, ok := unsigned(actionID[1]); !ok {
				return false
			}
			var vote [2][]byte
			if n, ok := tuple(c.item(), vote[:]); !ok || n != 2 || !isNull(vote[1]) && !validAnchor(vote[1]) {
				return false
			}
			if choice, ok := unsigned(vote[0]); !ok || choice > uint64(common.GovVoteAbstain) {
				return false
			}
		}
	}
	// The ledger decoder checks equality of decoded keys (not pointer
	// identities) for both maps, including non-canonical encodings.
	var votes common.VotingProcedures
	return c.pos == len(raw) && votes.UnmarshalCBOR(raw) == nil
}

func (t *Transaction) readProposals(raw []byte) bool {
	c := cursor{raw: raw}
	set, ok := c.set()
	if !ok || set.empty(&c) {
		return false
	}
	var coin big.Int
	for set.next(&c) {
		var fields [4][]byte
		if n, ok := tuple(c.item(), fields[:]); !ok || n != 4 {
			return false
		}
		deposit, ok := unsigned(fields[0])
		if !ok {
			return false
		}
		if account, ok := bytesOf(fields[1], 29); !ok || !isRewardAccount(account) {
			return false
		}
		if !validAnchor(fields[3]) || !validGovernanceAction(fields[2]) {
			return false
		}
		if deposit != 0 {
			t.Deposits.Add(&t.Deposits, coin.SetUint64(deposit))
		}
	}
	return c.pos == len(raw)
}

func validGovernanceAction(raw []byte) bool {
	var fields [5][]byte
	n, ok := tuple(raw, fields[:])
	if !ok || n == 0 {
		return false
	}
	kind, ok := unsigned(fields[0])
	if !ok {
		return false
	}
	if kind == 2 { // treasury withdrawals
		if n != 3 {
			return false
		}
		if _, ok := readWithdrawals(fields[1], false); !ok {
			return false
		}
	}
	// In the action array only the predecessor or policy hash can be null.
	for i := 1; i < n; i++ {
		field := fields[i]
		if isNull(field) && (i == 1 && kind != 2 || i == 2 && kind == 2 || i == 3 && kind == 0) {
			continue
		}
		if i == 2 && kind == 5 { // constitution: [anchor, optional script hash]
			var constitution [2][]byte
			if n, ok := tuple(field, constitution[:]); !ok || n != 2 || !validAnchor(constitution[0]) {
				return false
			}
			if !isNull(constitution[1]) {
				if _, ok := bytesOf(constitution[1], 28); !ok {
					return false
				}
			}
		} else if !nullFree(field) {
			return false
		}
	}
	var action conway.ConwayGovAction
	return action.UnmarshalCBOR(raw) == nil
}
