package marketplace

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

const (
	jobReceiptEscrow = iota
	jobReceiptResponse
	jobReceiptSupplier
	jobReceiptSignature
	jobReceiptChain
	jobReceiptFields
	jobReceiptPrompt
	jobReceiptCheckCount
)

const jobNotObject = "the receipt is not a JSON object"

type jobReceiptCheck struct {
	state, note string
}

type jobReceiptChecks [jobReceiptCheckCount]jobReceiptCheck

var jobReceiptFieldsLegacy = [...]string{"prompt_hash", "response_hash", "model", "prompt_tokens", "completion_tokens", "wallclock_ms", "supplier_pkh", "escrow_ref"}

var jobReceiptFieldsIdentity = [...]string{"prompt_hash", "response_hash", "model", "prompt_tokens", "completion_tokens", "wallclock_ms", "supplier_pkh", "escrow_ref", "agent_did"}

type jobVerifyArgs struct {
	EscrowRef    string          `json:"escrow_ref"`
	Receipt      json.RawMessage `json:"receipt"`
	Signature    Payload         `json:"receipt_signature"`
	Result       *Payload        `json:"result"`
	SupplierKey  string          `json:"supplier_pub_key_hex"`
	SubmittedRef string          `json:"submitted_ref"`
}

type jobVerified struct {
	verdict, escrowRef, supplier, layout, keyFrom string
	agent                                         *string
	submitted                                     *jobSubmittedReceipt
	checks                                        jobReceiptChecks
}

func decodeJobReceipt(raw json.RawMessage) (*jobObject, error) {
	value, ok := parseJobJSON(string(raw))
	if text, isText := value.(string); isText {
		value, ok = parseJobJSON(text)
	}
	if !ok {
		return nil, errors.New("the receipt text is not valid JSON; pass the receipt exactly as vector_marketplace_get_job returned it.")
	}
	r, _ := value.(*jobObject)
	return r, nil
}

func jobDecodeHex(dst []byte, s string) bool {
	if len(s) != hex.EncodedLen(len(dst)) {
		return false
	}
	_, err := hex.Decode(dst, []byte(s))
	return err == nil
}

func jobFieldsProblem(r *jobObject, agent *string) string {
	fields, kind := jobReceiptFieldsLegacy[:], "a legacy escrow"
	if agent != nil {
		fields, kind = jobReceiptFieldsIdentity[:], "an identity-marketplace escrow"
	}
	var missing, extra []string
	for _, f := range fields {
		if _, set := r.values[f]; !set {
			missing = append(missing, f)
		}
	}
	for _, f := range jobKeyOrder(r.keys) {
		if !slices.Contains(fields, f) {
			extra = append(extra, f)
		}
	}
	if len(missing) != 0 || len(extra) != 0 {
		listed := func(names []string) string {
			clipped := make([]string, min(5, len(names)))
			for i := range clipped {
				clipped[i] = jobSliceUnits(names[i], 40)
			}
			s := strings.Join(clipped, ", ")
			if len(names) > 5 {
				s += fmt.Sprintf(" and %d more", len(names)-5)
			}
			return s
		}
		var why []string
		if len(missing) != 0 {
			why = append(why, "it lacks "+listed(missing))
		}
		if len(extra) != 0 {
			why = append(why, "it has fields the layout does not have: "+listed(extra))
		}
		return fmt.Sprintf("a receipt for %s has exactly the %d receipt fields; %s", kind, len(fields), strings.Join(why, "; "))
	}
	if agent != nil && r.values["agent_did"] != *agent {
		return "the receipt's agent_did is not did:vector:<the escrow's agent_id>: it names another agent than the one the buyer hired"
	}
	return ""
}

type jobReceiptInput struct {
	receipt                               *jobObject
	result                                *Payload
	signature, ref, key, supplier, prompt string
	agent                                 *string
	submitted                             *jobSubmittedReceipt
	onChainNote                           string
}

// Check the chain binding independently of the signature and of any value
// the supplier served. No partial check produces a verified verdict.
func checkJobReceipt(i jobReceiptInput) (jobReceiptChecks, string) {
	var checks jobReceiptChecks
	for j := range checks {
		checks[j].state = "pass"
	}
	fail := func(j int, note string) { checks[j] = jobReceiptCheck{"fail", note} }
	r := i.receipt
	if r == nil {
		for j := range checks {
			fail(j, jobNotObject)
		}
	}
	if i.result == nil {
		checks[jobReceiptResponse] = jobReceiptCheck{"skipped", "no report text given"}
	}
	if i.submitted == nil {
		note := i.onChainNote
		if note == "" {
			note = "Submitted output not locatable"
		}
		checks[jobReceiptChain] = jobReceiptCheck{"skipped", note}
	}
	if r != nil {
		if r.values["escrow_ref"] != i.ref {
			fail(jobReceiptEscrow, "the receipt names another escrow")
		}
		if i.result != nil {
			hash, _ := r.text("response_hash")
			var expected [sha256.Size]byte
			if !jobDecodeHex(expected[:], hash) {
				fail(jobReceiptResponse, "the receipt has no response_hash")
			} else if got := sha256.Sum256([]byte(jobUTF8(string(*i.result)))); got != expected {
				fail(jobReceiptResponse, "the hash of the text given is not the receipt's response_hash; pass the result exactly as vector_marketplace_get_job returned it")
			}
		}
		var key [ed25519.PublicKeySize]byte
		haveKey := jobDecodeHex(key[:], i.key)
		if !haveKey {
			fail(jobReceiptSupplier, "the supplier public key is not 32 bytes of hex")
		} else {
			hash := common.Blake2b224Hash(key[:]).String()
			namedSupplier, _ := r.text("supplier_pkh")
			receiptMatch, escrowMatch := strings.EqualFold(namedSupplier, hash), strings.EqualFold(i.supplier, hash)
			switch {
			case !receiptMatch && !escrowMatch:
				fail(jobReceiptSupplier, "the key hashes to neither receipt.supplier_pkh nor the escrow's supplier_pkh")
			case !receiptMatch:
				fail(jobReceiptSupplier, "the key does not hash to receipt.supplier_pkh")
			case !escrowMatch:
				fail(jobReceiptSupplier, "the key does not hash to the escrow's supplier_pkh")
			}
		}
		var sig [ed25519.SignatureSize]byte
		haveSig := jobDecodeHex(sig[:], i.signature)
		var encoded []byte
		if i.submitted != nil || haveKey && haveSig {
			encoded = appendJobJSON([]byte(`{"receipt":`), r, true)
		}
		switch {
		case !haveSig:
			fail(jobReceiptSignature, "the signature is not 64 bytes of hex")
		case !haveKey:
			fail(jobReceiptSignature, "there is no usable public key to check it with")
		case !outbound.Verify(key[:], sig[:], encoded[len(`{"receipt":`):]):
			fail(jobReceiptSignature, "the signature does not verify against that key and this receipt")
		}
		if i.submitted != nil {
			encoded = postAppendJSONString(append(encoded, `,"signature":`...), i.signature)
			hash := postSHA256(append(encoded, '}'))
			if !strings.EqualFold(hash, i.submitted.hash) {
				fail(jobReceiptChain, "the hash on chain is not the hash of this signed receipt")
			}
		}
		if why := jobFieldsProblem(r, i.agent); why != "" {
			fail(jobReceiptFields, why)
		}
		if prompt, ok := r.text("prompt_hash"); !ok || !strings.EqualFold(prompt, i.prompt) {
			fail(jobReceiptPrompt, "the receipt's prompt_hash is not the escrow's prompt_hash: it was made for another request")
		}
	}
	verdict := "verified"
	for _, check := range checks {
		if check.state == "fail" {
			return checks, "failed"
		}
		if check.state == "skipped" {
			verdict = "incomplete"
		}
	}
	return checks, verdict
}

func (s jobService) supplierKey(ctx context.Context, posted escrowOutput, refuse jobRefusal) (string, error) {
	advert, err := s.supplierAdvert(ctx, posted, false, refuse)
	if err != nil {
		return "", err
	}
	unreadable := func(why string) error {
		return refuse(fmt.Sprintf("the supplier's public key could not be read (%s); pass supplier_pub_key_hex.", why))
	}
	status, raw, err := s.call(ctx, http.MethodGet, supplierEndpoint(advert.Endpoint, "/capability"), supplierHeaders(false), nil, jobKeyLimit, jobKeyBudget)
	if err != nil {
		why, _ := supplierFailure(err, jobKeyLimit, jobKeyBudget)
		return "", unreadable(why)
	}
	if status != http.StatusOK {
		if status < 400 || status >= 500 {
			observe.Fail(ctx)
		}
		return "", unreadable(fmt.Sprintf("the supplier answered %d", status))
	}
	key, _ := supplierObject(supplierText(raw)).text("pub_key_hex")
	var decoded [ed25519.PublicKeySize]byte
	if !jobDecodeHex(decoded[:], key) {
		observe.Fail(ctx)
		return "", unreadable("its /capability answer has no usable pub_key_hex")
	}
	return key, nil
}

func (s jobService) verify(ctx context.Context, args jobVerifyArgs) (jobVerified, error) {
	receipt, err := decodeJobReceipt(args.Receipt)
	if err != nil {
		return jobVerified{}, err
	}
	ref, err := jobRef(args.EscrowRef)
	if err != nil {
		return jobVerified{}, err
	}
	var submitted *escrowOutputRef
	if given := ledger.Trim(args.SubmittedRef); given != "" {
		at, err := jobRef(given)
		if err != nil {
			return jobVerified{}, err
		}
		submitted = &at
	}
	canonical := ref.String()
	refuse := func(why string) error { return fmt.Errorf("Cannot verify a receipt for escrow %s: %s", canonical, why) }
	posted, err := s.readEscrow(ctx, ref)
	if err != nil {
		return jobVerified{}, err
	}
	if why := jobNotPost(posted.datum); why != "" {
		return jobVerified{}, refuse(why)
	}
	v := jobVerified{escrowRef: canonical, keyFrom: "argument", supplier: posted.datum.fieldHex(escrowSupplier), layout: jobLayout(posted.identity)}
	if posted.identity {
		agent := "did:vector:" + posted.datum.fieldHex(escrowAgentID)
		v.agent = &agent
	}
	key := ledger.Trim(args.SupplierKey)
	if key == "" {
		v.keyFrom = "capability"
		key, err = s.supplierKey(ctx, posted, refuse)
		if err != nil {
			return jobVerified{}, err
		}
	}
	found, note := s.locateSubmittedReceipt(ctx, posted, submitted)
	v.submitted = found
	v.checks, v.verdict = checkJobReceipt(jobReceiptInput{
		receipt: receipt, result: args.Result, signature: ledger.Trim(string(args.Signature)), key: key, ref: canonical,
		supplier: v.supplier, prompt: posted.datum.fieldHex(escrowPromptHash), agent: v.agent, submitted: found, onChainNote: note,
	})
	return v, nil
}
