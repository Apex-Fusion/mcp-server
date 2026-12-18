package marketplace

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const jobMayHaveClaimed = " It may have claimed the escrow anyway, so check its state before sending again; if it stays Open, reclaim it after deliver_by."

var jobID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type jobService struct {
	c    *provider.Client
	d    *deployment.Deployment
	call supplierCall
}

type jobBuyerArgs struct {
	EscrowRef    string `json:"escrow_ref"`
	BuyerAddress string `json:"buyerAddress"`
}

type jobSendArgs struct {
	jobBuyerArgs
	Payload Payload `json:"payload"`
}

type jobPollArgs struct {
	jobBuyerArgs
	JobID string `json:"job_id"`
}

type jobSent struct {
	JobID      string  `json:"job_id"`
	Status     Payload `json:"status"`
	EscrowRef  string  `json:"escrow_ref"`
	Capability string  `json:"capability_id"`
}

type jobPolled struct {
	escrowRef, supplier string
	deliverBy           int64
	jobView
}

type jobView struct {
	state, status, reason, message, result, signature string
	receipt                                           *jobObject
	submitted                                         *string
}

func (s jobService) readEscrow(ctx context.Context, ref escrowOutputRef) (escrowOutput, error) {
	return readEscrowOutput(ctx, s.c, s.d, ref)
}

func jobBuyerKey(address string, refuse jobRefusal) (string, error) {
	key, err := ledger.KeyHash(address)
	if err != nil {
		return "", refuse("buyerAddress must be the wallet address (a key address) the escrow was posted from.")
	}
	return key, nil
}

// A copied buyer_pkh is not proof. The transaction that made the exact
// Post output must spend an input from the buyer's payment key.
func (s jobService) checkBuyer(ctx context.Context, posted escrowOutput, buyer, address string, refuse jobRefusal) error {
	if why := jobNotPost(posted.datum); why != "" {
		return refuse(why)
	}
	if posted.datum.fieldHex(escrowBuyer) != buyer {
		return refuse(fmt.Sprintf("it was not posted by %s.", render.Cell(address, 120)))
	}
	funders, err := TxInputCreds(ctx, s.c, posted.ref.hash)
	if err != nil {
		return refuse(fmt.Sprintf("could not check who funded it (%s).", err))
	}
	if !slices.Contains(funders, buyer) {
		return refuse(fmt.Sprintf("the transaction that posted it has no input from %s, so that wallet did not fund it.", render.Cell(address, 120)))
	}
	return nil
}

func jobRequest(ref, wire string) []byte {
	body := append(make([]byte, 0, len(ref)+len(wire)+80), `{"escrow_ref":`...)
	body = postAppendRawJSONString(body, ref)
	body = append(body, `,"payload":`...)
	body = postAppendRawJSONString(body, wire)
	return append(body, '}')
}

func (s jobService) send(ctx context.Context, args jobSendArgs, entered time.Time) (jobSent, error) {
	ctx, cancel := context.WithDeadline(ctx, entered.Add(jobSendBudget))
	defer cancel()
	ref, err := jobRef(args.EscrowRef)
	if err != nil {
		return jobSent{}, err
	}
	canonical := ref.String()
	refuse := func(why string) error {
		return fmt.Errorf("Cannot send a job for escrow %s: %s Nothing was sent.", canonical, why)
	}
	if args.Payload == "" {
		return jobSent{}, refuse("the payload must be a non-empty string.")
	}
	buyer, err := jobBuyerKey(args.BuyerAddress, refuse)
	if err != nil {
		return jobSent{}, err
	}
	posted, err := s.readEscrow(ctx, ref)
	if err != nil {
		return jobSent{}, err
	}
	live, err := resolveEscrowOutput(ctx, s.c, s.d, posted)
	if err != nil {
		return jobSent{}, err
	}
	if err := s.checkBuyer(ctx, posted, buyer, args.BuyerAddress, refuse); err != nil {
		return jobSent{}, err
	}
	if live == nil {
		return jobSent{}, refuse("no live output was found for it (it may be finished, or the chain index may be behind).")
	}
	if live.datum.state != escrowOpen {
		return jobSent{}, refuse(fmt.Sprintf("it is %s and a job can only be sent while it is Open.", escrowStateNames[live.datum.state]))
	}
	advert, err := s.supplierAdvert(ctx, posted, true, refuse)
	if err != nil {
		return jobSent{}, err
	}
	wire := WirePayload(string(args.Payload))
	if postSHA256([]byte(wire)) != posted.datum.fieldHex(escrowPromptHash) {
		return jobSent{}, refuse("the payload does not match the escrow's prompt_hash: it must be exactly the payload the escrow was posted with.")
	}
	body := jobRequest(canonical, wire)
	if len(body) > jobRequestLimit {
		return jobSent{}, refuse(fmt.Sprintf("the request is %d bytes, over the %d byte limit.", len(body), jobRequestLimit))
	}
	spent := max(time.Since(entered), 0)
	left := jobSendBudget - spent
	if left < jobClaimBudget {
		return jobSent{}, refuse(fmt.Sprintf("the checks before the send took %d s of the %d s this call may use, which leaves less than the %d s a supplier may need to claim the escrow and answer; send again.",
			(spent+time.Second-1)/time.Second, jobSendBudget/time.Second, jobClaimBudget/time.Second))
	}
	failed := func(why string, mayHaveClaimed bool) error {
		message := "Could not send the job for escrow " + canonical + ": " + why + "."
		if mayHaveClaimed {
			message += jobMayHaveClaimed
		}
		return errors.New(message)
	}
	// The only POST to a supplier. Do not retry a Claim after an uncertain reply.
	status, raw, err := s.call(ctx, http.MethodPost, supplierEndpoint(advert.Endpoint, "/v1/job"), supplierHeaders(true), body, jobResponseLimit, left)
	if err != nil {
		return jobSent{}, failed(supplierFailure(err, jobResponseLimit, left))
	}
	answer := supplierObject(supplierText(raw))
	if status != http.StatusAccepted {
		if status < 400 || status >= 500 {
			observe.Fail(ctx)
		}
		reason, message := supplierSaid(status, answer)
		detail := strings.TrimRightFunc(render.Cell(jobUTF8(message), 200), func(r rune) bool { return r == '.' || jobSpace(r) })
		why := fmt.Sprintf("the supplier answered %d (%s)", status, render.Cell(jobUTF8(reason), 64))
		if detail != "" {
			why += ": " + detail
		}
		return jobSent{}, failed(why, status < 400 || status >= 500)
	}
	id, _ := answer.text("job_id")
	if !jobID.MatchString(id) {
		observe.Fail(ctx)
		return jobSent{}, failed("the supplier answered 202 but returned no usable job id", true)
	}
	return jobSent{JobID: id, Status: Payload(supplierStatus(answer)), EscrowRef: canonical, Capability: advert.Capability}, nil
}

func (s jobService) poll(ctx context.Context, args jobPollArgs) (jobPolled, error) {
	ref, err := jobRef(args.EscrowRef)
	if err != nil {
		return jobPolled{}, err
	}
	canonical := ref.String()
	refuse := func(why string) error {
		return fmt.Errorf("Cannot poll a job for escrow %s: %s Nothing was sent.", canonical, why)
	}
	if !jobID.MatchString(args.JobID) {
		return jobPolled{}, refuse("the job id must be 1 to 128 letters, digits, hyphens or underscores.")
	}
	buyer, err := jobBuyerKey(args.BuyerAddress, refuse)
	if err != nil {
		return jobPolled{}, err
	}
	// The Post stays readable after settlement, and all poll bindings come
	// from it. Neither the node nor the spend chain is needed for this GET.
	posted, err := s.readEscrow(ctx, ref)
	if err != nil {
		return jobPolled{}, err
	}
	if err := s.checkBuyer(ctx, posted, buyer, args.BuyerAddress, refuse); err != nil {
		return jobPolled{}, err
	}
	advert, err := s.supplierAdvert(ctx, posted, false, refuse)
	if err != nil {
		return jobPolled{}, err
	}
	status, raw, err := s.call(ctx, http.MethodGet, supplierEndpoint(advert.Endpoint, "/v1/job/"+args.JobID), supplierHeaders(false), nil, jobResponseLimit, jobPollBudget)
	if err != nil {
		why, _ := supplierFailure(err, jobResponseLimit, jobPollBudget)
		return jobPolled{}, fmt.Errorf("Could not poll job %s of escrow %s: %s.", args.JobID, canonical, why)
	}
	view := parseJobResponse(status, supplierText(raw), ref)
	if view.state == "failed" {
		if status < 400 || status >= 500 {
			observe.Fail(ctx)
		} else {
			observe.Refuse(ctx)
		}
	}
	return jobPolled{escrowRef: canonical, supplier: advert.Supplier, deliverBy: jobDatumInt(posted.datum, escrowDeliverBy), jobView: view}, nil
}

func parseJobResponse(status int, text string, ref escrowOutputRef) jobView {
	answer := supplierObject(text)
	if answer != nil {
		if echoed, exists := answer.values["escrow_ref"]; exists {
			echo, _ := echoed.(string)
			parsed, err := jobRef(echo)
			if err != nil || parsed != ref {
				return jobView{state: "failed", reason: "escrow_mismatch", message: fmt.Sprintf("The supplier's answer is for another escrow than %s; it is not used.", ref)}
			}
		}
	}
	switch status {
	case http.StatusAccepted:
		return jobView{state: "pending", status: supplierStatus(answer)}
	case http.StatusOK:
		if answer == nil {
			return jobView{state: "failed", reason: "malformed_response", message: "The supplier answered 200 with something that is not a JSON object."}
		}
		receipt, _ := answer.values["receipt"].(*jobObject)
		signature, _ := answer.text("receipt_signature")
		if receipt == nil || signature == "" {
			return jobView{state: "failed", reason: "malformed_response", message: "The supplier answered 200 without a receipt object and a non-empty receipt_signature."}
		}
		var submitted *string
		if at, ok := answer.text("submitted_ref"); ok {
			if parsed, err := jobRef(at); err == nil {
				canonical := parsed.String()
				submitted = &canonical
			}
		}
		return jobView{state: "done", result: jobResult(answer, text), receipt: receipt, signature: signature, submitted: submitted}
	default:
		reason, message := supplierSaid(status, answer)
		return jobView{state: "failed", reason: reason, message: message}
	}
}

func jobResult(answer *jobObject, text string) string {
	if choices, ok := answer.values["choices"].([]any); ok && len(choices) != 0 {
		if choice, ok := choices[0].(*jobObject); ok {
			message, _ := choice.values["message"].(*jobObject)
			if result, ok := message.text("content"); ok {
				return result
			}
		}
	}
	if output, ok := answer.values["output"].([]any); ok {
		var b strings.Builder
		found := false
		for _, entry := range output {
			item, ok := entry.(*jobObject)
			if !ok || item.values["type"] != "message" || item.values["role"] != "assistant" {
				continue
			}
			parts, _ := item.values["content"].([]any)
			for _, entry := range parts {
				part, ok := entry.(*jobObject)
				if ok && part.values["type"] == "output_text" {
					if words, ok := part.text("text"); ok {
						b.WriteString(words)
						found = true
					}
				}
			}
		}
		if found {
			return b.String()
		}
	}
	if content, ok := answer.text("content"); ok {
		return content
	}
	if audio, ok := answer.text("audio_b64"); ok {
		return audio
	}
	return text
}
