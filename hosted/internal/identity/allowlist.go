package identity

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	"github.com/blinklabs-io/gouroboros/ledger/common"
)

func idBytes(id string) (common.Blake2b256, bool) {
	var out common.Blake2b256
	if len(id) != 2*len(out) {
		return out, false
	}
	for i := range len(id) {
		c := id[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return out, false
		}
	}
	_, _ = hex.Decode(out[:], []byte(id))
	return out, true
}

func pairNode(a, b common.Blake2b256) common.Blake2b256 {
	if bytes.Compare(a[:], b[:]) > 0 {
		a, b = b, a
	}
	var joined [64]byte
	copy(joined[:32], a[:])
	copy(joined[32:], b[:])
	return common.Blake2b256Hash(joined[:])
}

func allowlistLeaves(ids []string) ([]common.Blake2b256, error) {
	if len(ids) == 0 {
		return nil, errors.New("the allowlist holds no identifier")
	}
	leaves := make([]common.Blake2b256, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for i, id := range ids {
		b, ok := idBytes(id)
		if !ok {
			return nil, errors.New("the allowlist holds an entry that is not an identifier (64 lowercase hex characters)")
		}
		seen[id] = struct{}{}
		leaves[i] = common.Blake2b256Hash(b[:])
	}
	if len(seen) != len(ids) {
		return nil, errors.New("the allowlist holds an identifier twice")
	}
	slices.SortFunc(leaves, func(a, b common.Blake2b256) int { return bytes.Compare(a[:], b[:]) })
	return leaves, nil
}

// foldLevel replaces a level in place. An unpaired last node moves up unchanged.
func foldLevel(nodes []common.Blake2b256) []common.Blake2b256 {
	i := 0
	for ; i+1 < len(nodes); i += 2 {
		nodes[i/2] = pairNode(nodes[i], nodes[i+1])
	}
	if i < len(nodes) {
		nodes[i/2] = nodes[i]
	}
	return nodes[:(len(nodes)+1)/2]
}

// AllowlistRoot returns the Aiken Merkle root, or an empty string for invalid input.
func AllowlistRoot(ids []string) string {
	nodes, err := allowlistLeaves(ids)
	if err != nil {
		return ""
	}
	for len(nodes) > 1 {
		nodes = foldLevel(nodes)
	}
	return nodes[0].String()
}

// AllowlistProof returns the siblings of id in order from its leaf to the root.
func AllowlistProof(ids []string, id string) ([]string, error) {
	nodes, err := allowlistLeaves(ids)
	if err != nil {
		return nil, err
	}
	b, ok := idBytes(id)
	if !ok {
		return nil, fmt.Errorf("%s is not on the adoption allowlist", id)
	}
	position := slices.Index(nodes, common.Blake2b256Hash(b[:]))
	if position < 0 {
		return nil, fmt.Errorf("%s is not on the adoption allowlist", id)
	}
	proof := []string{}
	for len(nodes) > 1 {
		if sibling := position ^ 1; sibling < len(nodes) {
			proof = append(proof, nodes[sibling].String())
		}
		nodes = foldLevel(nodes)
		position >>= 1
	}
	return proof, nil
}

func VerifyAllowlistProof(root, id string, proof []string) bool {
	want, ok := idBytes(root)
	if !ok {
		return false
	}
	b, ok := idBytes(id)
	if !ok {
		return false
	}
	node := common.Blake2b256Hash(b[:])
	for _, sibling := range proof {
		s, ok := idBytes(sibling)
		if !ok {
			return false
		}
		node = pairNode(node, s)
	}
	return node == want
}
