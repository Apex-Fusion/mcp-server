package wallet

import (
	"encoding/hex"
	"errors"
	"fmt"
)

const (
	walletTxMaxBytes = 16_384
	walletTxMaxDepth = 64
)

var (
	errWalletCBOR      = errors.New("txCbor does not decode as a transaction (expected the hex CBOR of a built transaction), so it cannot be evaluated.")
	errWalletCBORDepth = fmt.Errorf("txCbor is nested deeper than %d levels. It cannot be evaluated.", walletTxMaxDepth)
)

func checkWalletTxSize(field, encoded string) error {
	if len(encoded) > 2*walletTxMaxBytes {
		return fmt.Errorf("%s is longer than %d hex characters (%d bytes, the most that the ledger accepts in a transaction).", field, 2*walletTxMaxBytes, walletTxMaxBytes)
	}
	return nil
}

// Read the body fee and check the full CBOR envelope, including CBOR under
// tag 24. Do not pass caller data to a ledger decoder or allocate for sizes
// declared by that data. Ogmios checks the ledger rules.
func walletTransactionFee(encoded string) (uint64, error) {
	if err := checkWalletTxSize("txCbor", encoded); err != nil {
		return 0, err
	}
	raw, err := hex.DecodeString(encoded)
	if err != nil {
		return 0, errWalletCBOR
	}
	scan := walletCBORScan{rest: raw}
	if _, err := scan.item(0, cborSpot{zone: txRoot}); err != nil {
		return 0, err
	}
	if !scan.hasFee || !scan.unsignedFee || len(scan.rest) != 0 {
		return 0, errWalletCBOR
	}
	return scan.fee, nil
}

type cborZone uint8

const (
	txRoot cborZone = iota
	txBody
	txWitness
	txTail
	txEmbedded
)

type cborSpot struct {
	zone       cborZone
	containers int
	mapKey     bool
}

type walletCBORScan struct {
	rest                []byte
	fee                 uint64
	hasFee, unsignedFee bool
}

type walletCBORHead struct {
	major, info byte
	arg         uint64
}

func (h walletCBORHead) indefinite() bool { return h.info == 31 }

func (s *walletCBORScan) take(n uint64) ([]byte, error) {
	if n > uint64(len(s.rest)) {
		return nil, errWalletCBOR
	}
	p := s.rest[:n]
	s.rest = s.rest[n:]
	return p, nil
}

func (s *walletCBORScan) head() (walletCBORHead, error) {
	var h walletCBORHead
	if len(s.rest) == 0 {
		return h, errWalletCBOR
	}
	h.major, h.info = s.rest[0]>>5, s.rest[0]&31
	s.rest = s.rest[1:]
	switch {
	case h.info < 24:
		h.arg = uint64(h.info)
	case h.info <= 27:
		arg, err := s.take(1 << (h.info - 24))
		if err != nil {
			return h, err
		}
		for _, b := range arg {
			h.arg = h.arg<<8 | uint64(b)
		}
	case h.indefinite() && h.major >= 2 && h.major <= 5:
	default:
		return h, errWalletCBOR
	}
	return h, nil
}

func (s *walletCBORScan) item(depth int, spot cborSpot) (walletCBORHead, error) {
	h, err := s.head()
	if err != nil {
		return h, err
	}
	if h.major >= 4 && h.major <= 6 && depth >= walletTxMaxDepth {
		return h, errWalletCBORDepth
	}
	switch h.major {
	case 2, 3:
		_, size, err := s.stringBytes(h, false)
		if err != nil {
			return h, err
		}
		// Empty bytes in the body can be asset names, not addresses or hashes.
		if h.major == 2 && size == 0 && spot.zone == txBody && !(spot.mapKey && spot.containers > 3) {
			return h, errWalletCBOR
		}
	case 4, 5:
		return h, s.container(h, depth, spot)
	case 6:
		if h.arg == 24 && len(s.rest) > 0 && s.rest[0]>>5 == 2 {
			str, err := s.head()
			if err != nil {
				return h, err
			}
			p, _, err := s.stringBytes(str, true)
			if err != nil {
				return h, err
			}
			embedded := walletCBORScan{rest: p}
			if _, err := embedded.item(depth+1, cborSpot{zone: txEmbedded}); err != nil {
				return h, err
			}
			if len(embedded.rest) != 0 {
				return h, errWalletCBOR
			}
		} else {
			spot.mapKey = false
			_, err = s.item(depth+1, spot)
			return h, err
		}
	case 7:
		// A transaction can have false, true and null only at the end of
		// the envelope and in nested records of the body.
		allowed := spot.zone == txTail && spot.containers == 1 || spot.zone == txBody && spot.containers >= 4
		if h.info < 20 || h.info > 22 || spot.mapKey || !allowed {
			return h, errWalletCBOR
		}
	}
	return h, nil
}

func (s *walletCBORScan) container(h walletCBORHead, depth int, spot cborSpot) error {
	isMap := h.major == 5
	body := isMap && spot.zone == txBody && depth == 1
	root := !isMap && spot.zone == txRoot && depth == 0
	count := h.arg
	if !h.indefinite() {
		available := uint64(len(s.rest))
		if isMap {
			available /= 2
		}
		if count > available {
			return errWalletCBOR
		}
		if isMap {
			count *= 2
		}
	}
	spot.containers++
	feeNext := false
	for i := uint64(0); h.indefinite() || i < count; i++ {
		spot.mapKey = isMap && i%2 == 0
		if h.indefinite() && len(s.rest) > 0 && s.rest[0] == 0xff {
			if isMap && !spot.mapKey {
				return errWalletCBOR
			}
			s.rest = s.rest[1:]
			break
		}
		if root {
			switch i {
			case 0:
				spot.zone = txBody
			case 1:
				spot.zone = txWitness
			default:
				spot.zone = txTail
			}
		}
		child, err := s.item(depth+1, spot)
		if err != nil {
			return err
		}
		if body && !s.hasFee {
			if spot.mapKey {
				feeNext = child.major == 0 && child.arg == 2
			} else if feeNext {
				s.fee, s.hasFee, s.unsignedFee = child.arg, true, child.major == 0
			}
		}
	}
	return nil
}

func (s *walletCBORScan) stringBytes(h walletCBORHead, keep bool) ([]byte, int, error) {
	if !h.indefinite() {
		p, err := s.take(h.arg)
		return p, len(p), err
	}
	// Ordinary strings need only their total length. An embedded item can
	// use its first chunk as-is until there is a second nonempty chunk.
	var data []byte
	var copied bool
	size := 0
	for len(s.rest) > 0 {
		if s.rest[0] == 0xff {
			s.rest = s.rest[1:]
			return data, size, nil
		}
		chunk, err := s.head()
		if err != nil || chunk.major != h.major || chunk.indefinite() {
			return nil, 0, errWalletCBOR
		}
		p, err := s.take(chunk.arg)
		if err != nil {
			return nil, 0, err
		}
		if keep && len(p) != 0 {
			if data == nil {
				data = p
			} else {
				if !copied {
					data = data[:len(data):len(data)]
					copied = true
				}
				data = append(data, p...)
			}
		}
		size += len(p)
	}
	return nil, 0, errWalletCBOR
}
