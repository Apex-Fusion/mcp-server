package history

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/agents"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/render"
)

const (
	timeClaimNote = "The time is the claim of the caller. The tool cannot prove when the signature was made. An auditor needs a time anchor, for example a transaction."
	notFound      = "https://www.w3.org/ns/did#NOT_FOUND"
)

var versionID = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,15})$`)

type checkID int

const (
	timeAge checkID = iota
	versionCheck
	documentCheck
	currentCheck
	windowCheck
	statusCheck
	invalidFromCheck
	keyListed
	keyMatches
	signatureCheck
	checkCount
)

var checks = [checkCount]struct{ id, label string }{
	timeAge:          {"time_age", "The time is at least 10 minutes before now and before the tip block of the node"},
	versionCheck:     {"version", "The DID has a version at the time"},
	documentCheck:    {"document", "The version has a DID document: the DID is not deactivated or invalidated at the time"},
	currentCheck:     {"gateway_current", "The tip of the node is at most 10 minutes old, and the ledger tip of the gateway is at most 30 blocks behind it"},
	windowCheck:      {"version_window", "The time lies inside the version: the version started at or before the time, and the next update, when there is one, is after the time"},
	statusCheck:      {"status", "The effective status of the version is active"},
	invalidFromCheck: {"invalid_from", "No invalid-from time lies at or before the time"},
	keyListed:        {"key_listed", "The version lists the key for the purpose"},
	keyMatches:       {"key_matches", "The key in the document is the key that was given"},
	signatureCheck:   {"signature", "The Ed25519 signature verifies over the message with that key"},
}

type checkLine struct {
	ID     string  `json:"id"`
	Label  string  `json:"label"`
	Result string  `json:"result"`
	Reason *string `json:"reason"`
	Detail string  `json:"detail"`
}

type versionFacts struct {
	ID         *string `json:"version_id"`
	NextID     *string `json:"next_version_id"`
	Created    *string `json:"created"`
	Updated    *string `json:"updated"`
	NextUpdate *string `json:"next_update"`
}

type statusFacts struct {
	Status          *string `json:"status"`
	Effective       *string `json:"effective"`
	EffectiveReason *string `json:"effective_reason"`
	Reason          *string `json:"reason"`
	At              *string `json:"at"`
	InvalidFrom     *string `json:"invalid_from"`
}

type nowFacts struct {
	Effective       *string      `json:"effective"`
	EffectiveReason *string      `json:"effective_reason"`
	Deactivated     bool         `json:"deactivated"`
	InvalidFrom     *string      `json:"invalid_from"`
	Details         *statusFacts `json:"details"`
	DetailsRead     string       `json:"details_read"`
}

type messageFacts struct {
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type tipFacts struct {
	Gateway *int64 `json:"gateway"`
	Node    *int64 `json:"node"`
}

type result struct {
	Verdict      string                `json:"verdict"`
	Valid        bool                  `json:"valid"`
	Reason       *string               `json:"reason"`
	Summary      string                `json:"summary"`
	DID          string                `json:"did"`
	At           string                `json:"at"`
	Purpose      string                `json:"purpose"`
	Key          keyRef                `json:"key"`
	Message      messageFacts          `json:"message"`
	Asked        bool                  `json:"asked"`
	HTTPStatus   *int                  `json:"http_status"`
	Tips         tipFacts              `json:"tips"`
	Version      *versionFacts         `json:"version"`
	StatusAtTime *statusFacts          `json:"status_at_time"`
	Now          nowFacts              `json:"status_now"`
	ListedKeys   []listedKey           `json:"listed_keys"`
	MoreKeys     int                   `json:"more_keys"`
	Checks       [checkCount]checkLine `json:"checks"`
	TimeNote     string                `json:"time_note"`

	hasDocument     bool
	listedPublicKey *string
}

func (r *result) record(id checkID, outcome, reason, detail string) {
	var why *string
	if reason != "" {
		why = &reason
	}
	r.Checks[id] = checkLine{ID: checks[id].id, Label: checks[id].label, Result: outcome, Reason: why, Detail: detail}
}

func (r *result) finish(because string) *result {
	r.Verdict = "valid"
	for id, line := range &r.Checks {
		switch line.Result {
		case "":
			r.record(checkID(id), "not_applicable", "", "Not checked: "+because+".")
		case "fail":
			// The first failure wins, including after an unknown check.
			if r.Verdict != "invalid" {
				r.Verdict, r.Reason, r.Summary = "invalid", line.Reason, line.Detail
			}
		case "unknown":
			if r.Verdict == "valid" {
				r.Verdict, r.Reason, r.Summary = "not_checked", line.Reason, line.Detail
			}
		}
	}
	r.Valid = r.Verdict == "valid"
	if r.Valid {
		r.Summary = fmt.Sprintf("The signature verifies with the key #%s. Version %s of the DID listed the key for %s, and the DID was active at %s.", r.Key.Hash, or(r.Version.ID, "(not given)"), r.Purpose, r.At)
	}
	return r
}

func (r *result) showListedKey(public string) {
	r.listedPublicKey = &public
	if r.Key.PublicKey == nil {
		r.Key.PublicKey = r.listedPublicKey
	}
}

func clean(value any, limit int) *string {
	text, _ := value.(string)
	if text = render.Cell(utf16Prefix(text, limit*4), limit); text != "" {
		return &text
	}
	return nil
}

func versionOf(meta map[string]any) *versionFacts {
	return &versionFacts{ID: clean(meta["versionId"], 32), NextID: clean(meta["nextVersionId"], 32), Created: clean(meta["created"], 32), Updated: clean(meta["updated"], 32), NextUpdate: clean(meta["nextUpdate"], 32)}
}

func statusOf(fields map[string]any) *statusFacts {
	if fields == nil {
		return nil
	}
	return &statusFacts{
		Status: clean(fields["status"], 32), Effective: clean(fields["effective"], 32), EffectiveReason: clean(fields["effectiveReason"], 64),
		Reason: clean(fields["reason"], 64), At: clean(fields["at"], 32), InvalidFrom: clean(fields["invalidFrom"], 32),
	}
}

func effectiveDetail(facts *statusFacts, raw any) string {
	shown := *facts.Effective
	if shown != raw {
		shown += " (the text has characters that are not shown)"
	}
	if facts.EffectiveReason != nil {
		shown += " (" + *facts.EffectiveReason + ")"
	}
	return shown
}

// judge uses only the historical answer and the local time and tip. The second
// result requests a display-only read of the current revocation details.
func judge(req request, answer *agents.GatewayAnswer, nowMS int64, node nodeTip) (*result, bool) {
	digest := sha256.Sum256(req.message)
	r := &result{
		DID: req.did, At: req.at, Purpose: req.purpose, Key: req.key,
		Message: messageFacts{Bytes: len(req.message), SHA256: hex.EncodeToString(digest[:])},
		Tips:    tipFacts{Node: node.height}, Now: nowFacts{DetailsRead: "not_needed"},
		ListedKeys: []listedKey{}, TimeNote: timeClaimNote,
	}
	var rawStatus, meta, doc map[string]any
	if answer != nil {
		meta, doc = answer.Result.DocumentMetadata, answer.Result.Document
		r.Asked, r.HTTPStatus, r.hasDocument = true, &answer.Status, doc != nil
		r.Tips.Gateway = gatewayTipOf(meta)
		r.Version = versionOf(meta)
		rawStatus, _ = meta["vectorStatus"].(map[string]any)
		r.StatusAtTime = statusOf(rawStatus)
		current, _ := meta["vectorCurrent"].(map[string]any)
		r.Now.Deactivated = meta["deactivated"] == true
		r.Now.Effective, r.Now.EffectiveReason = clean(current["effective"], 32), clean(current["effectiveReason"], 64)
		if r.StatusAtTime != nil {
			r.Now.InvalidFrom = r.StatusAtTime.InvalidFrom
		}
	}

	recentOnClock := req.atMS > nowMS-minAgeMS
	if recentOnClock || (node.height != nil && req.atMS > node.timeMS-minAgeMS) {
		detail := "The time is less than 10 minutes before the tip block of the node, or after it. A change after the time can still have fewer than 30 confirmations, and the gateway does not show it, so the tool cannot decide."
		if req.atMS > nowMS {
			detail = "The time is in the future. A signature cannot be made in the future, so the tool cannot decide."
		} else if recentOnClock {
			detail = "The time is less than 10 minutes before now. A change after the time can still have fewer than 30 confirmations, and the gateway does not show it, so the tool cannot decide."
		}
		r.record(timeAge, "unknown", "too_recent", detail)
		return r.finish("the time is too recent"), false
	}
	ageDetail := "The time is at least 10 minutes before now."
	if node.height != nil {
		ageDetail = "The time is at least 10 minutes before now, and at least 10 minutes before the tip block of the node."
	}
	r.record(timeAge, "pass", "", ageDetail)
	if answer == nil {
		r.record(versionCheck, "unknown", "answer_unreadable", "The gateway answer is not a DID resolution result, so the tool cannot decide.")
		return r.finish("the gateway answer cannot be read"), false
	}
	if problem := memberProblem(answer.Body); problem != "" {
		r.record(versionCheck, "unknown", "answer_unreadable", "The gateway answer "+problem+", so the tool cannot trust it. The tool cannot decide.")
		return r.finish("the gateway answer cannot be trusted"), false
	}
	status := answer.Status
	if member := answer.Result.ResolutionMetadata["error"]; member != nil {
		text := "unknown error"
		if gatewayError, ok := member.(map[string]any); ok {
			text = render.Cell(agents.ResolutionError(answer.Result), 160)
			if gatewayError["type"] == notFound && status == http.StatusNotFound {
				r.record(versionCheck, "fail", "did_not_found", "The DID did not exist at that time: the gateway has no confirmed version of it then ("+text+").")
				return r.finish("the DID has no version at that time"), false
			}
		}
		r.record(versionCheck, "unknown", "gateway_error", fmt.Sprintf("The gateway answered HTTP %d with an error (%s), so the tool cannot decide.", status, text))
		return r.finish("the gateway answered with an error"), false
	}

	if id, _ := meta["versionId"].(string); versionID.MatchString(id) {
		r.record(versionCheck, "pass", "", "The gateway has version "+id+" of the DID at that time.")
	} else {
		r.record(versionCheck, "unknown", "answer_unreadable", "The gateway answer gives no version id that is a whole number, so the tool cannot decide.")
	}
	if doc == nil {
		return withoutDocument(r, status, rawStatus), false
	}
	if status != http.StatusOK && status != http.StatusGone {
		r.record(versionCheck, "unknown", "answer_unreadable", fmt.Sprintf("The gateway answered HTTP %d with a DID document, so the tool cannot decide.", status))
		return r.finish("the gateway answer is not consistent"), false
	}
	if doc["id"] != req.did {
		r.record(versionCheck, "unknown", "answer_unreadable", "The DID document names another DID than the one that was asked for, so the tool cannot decide.")
		return r.finish("the gateway answer is not consistent"), false
	}
	r.record(documentCheck, "pass", "", "Version "+or(r.Version.ID, "(not given)")+" has a DID document: the DID was not deactivated at that time.")
	r.checkCurrent(node, nowMS)
	r.checkWindow(meta, req.atMS)
	if r.StatusAtTime == nil || r.StatusAtTime.Effective == nil {
		r.record(statusCheck, "unknown", "answer_unreadable", "The gateway answer does not give the effective status of the version, so the tool cannot decide.")
		return r.finish("the effective status is not known"), r.Now.Deactivated
	}
	r.checkStatus(rawStatus, req.atMS)
	why := r.checkKey(req, doc)
	return r.finish(why), r.Now.Deactivated
}

func withoutDocument(r *result, status int, rawStatus map[string]any) *result {
	effective := rawStatus["effective"]
	if status != http.StatusGone && !r.Now.Deactivated && effective != "revoked" && effective != "retired" {
		r.record(documentCheck, "unknown", "answer_unreadable", "The gateway answer has no DID document and does not say why, so the tool cannot decide.")
		return r.finish("the gateway answer has no DID document")
	}
	detail := "The DID was deactivated at that time, so it has no DID document then."
	if rawStatus["effectiveReason"] == "invalidated" {
		timeText := ""
		if r.Now.InvalidFrom != nil {
			timeText = " (" + *r.Now.InvalidFrom + ")"
		}
		detail = "An invalid-from time" + timeText + " at or before the time ended the DID, so it has no DID document then."
	} else if effective == "retired" {
		detail = "The DID was retired at that time, so it has no DID document then."
	}
	r.record(documentCheck, "fail", "deactivated", detail)
	if r.StatusAtTime != nil && r.StatusAtTime.Effective != nil && effective != "active" {
		r.record(statusCheck, "fail", "deactivated", "The effective status of the version is "+effectiveDetail(r.StatusAtTime, effective)+", not active.")
	}
	return r.finish("the DID has no DID document at that time")
}

func (r *result) checkCurrent(node nodeTip, nowMS int64) {
	gateway := r.Tips.Gateway
	switch {
	case gateway == nil:
		r.record(currentCheck, "unknown", "tip_unreadable", "The gateway answer does not give the ledger tip of the gateway (blockHeight and confirmations of vectorLedger), so the tool cannot tell whether the gateway is current. The tool cannot decide.")
	case node.height == nil:
		r.record(currentCheck, "unknown", "tip_unreadable", "The tool could not read the tip of the node ("+node.why+"), so it cannot tell whether the gateway is current. The tool cannot decide.")
	case nowMS-node.timeMS > maxNodeTipAgeMS:
		ageSeconds := (nowMS - node.timeMS + 999) / 1000
		r.record(currentCheck, "unknown", "tip_stale", fmt.Sprintf("The tip of the node (block %d) is %d seconds old. The limit is 600 seconds. A node that is behind is no reference for the tip of the chain, so the tool cannot tell whether the gateway is current. The tool cannot decide.", *node.height, ageSeconds))
	case *node.height-*gateway > maxGatewayLag:
		r.record(currentCheck, "unknown", "gateway_behind", fmt.Sprintf("The gateway is %d blocks behind the node: the tip of the gateway is block %d, and the tip of the node is block %d. A change after the tip of the gateway is not in its answer, so the tool cannot decide.", *node.height-*gateway, *gateway, *node.height))
	default:
		r.record(currentCheck, "pass", "", fmt.Sprintf("The tip of the node (block %d) is at most 10 minutes old, and the ledger tip of the gateway (block %d) is at most 30 blocks behind it.", *node.height, *gateway))
	}
}

func (r *result) checkWindow(meta map[string]any, atMS int64) {
	startValue, startShown := meta["updated"], r.Version.Updated
	if startValue == nil && meta["versionId"] == "0" {
		startValue, startShown = meta["created"], r.Version.Created
	}
	start, ok := timeOf(startValue)
	if !ok {
		r.record(windowCheck, "unknown", "answer_unreadable", "The gateway answer gives no time at which the version started (updated, or created for version 0) that the tool can read, so the tool cannot decide.")
		return
	}
	if start > atMS {
		r.record(windowCheck, "fail", "version_not_started", "The version started at "+*startShown+", after the time of the signature.")
		return
	}
	began := "The version started at " + *startShown + ", at or before the time"
	if meta["nextUpdate"] == nil {
		if meta["nextVersionId"] == nil {
			r.record(windowCheck, "pass", "", began+". The gateway shows no later version. A later version with fewer than 30 confirmations is not visible.")
			return
		}
		named := ""
		if r.Version.NextID != nil {
			named = " (version " + *r.Version.NextID + ")"
		}
		r.record(windowCheck, "unknown", "next_update_missing", "The gateway did not give nextUpdate, so the tool cannot apply the nextUpdate check. The DID has a later version"+named+", and the gateway did not give its time. The tool cannot rule out that the later version was made in the same second as the signature, so it cannot decide.")
		return
	}
	next, ok := timeOf(meta["nextUpdate"])
	switch {
	case !ok:
		r.record(windowCheck, "unknown", "answer_unreadable", "The gateway answer gives a next update that the tool cannot read, so the tool cannot decide.")
	case next > atMS:
		r.record(windowCheck, "pass", "", began+", and the next update "+*r.Version.NextUpdate+" is after the time.")
	case next == atMS:
		r.record(windowCheck, "fail", "ambiguous_second", "The DID changed at "+*r.Version.NextUpdate+", in the same second as the signature (the next update equals the time). The tool cannot tell whether the signature came before or after the change, so the signature does not pass.")
	default:
		r.record(windowCheck, "fail", "version_superseded", "A later version of the DID started at "+*r.Version.NextUpdate+", before the time of the signature, so this version was not the one in force.")
	}
}

func (r *result) checkStatus(raw map[string]any, atMS int64) {
	effective := raw["effective"]
	switch {
	case effective != "active":
		r.record(statusCheck, "fail", "status_not_active", "The effective status of the version is "+effectiveDetail(r.StatusAtTime, effective)+", not active.")
	case (raw["status"] == "active" || raw["status"] == "suspended") && raw["effectiveReason"] == nil:
		r.record(statusCheck, "pass", "", "The effective status of the version is active.")
	default:
		r.record(statusCheck, "unknown", "answer_unreadable", "The status and the effective status of the version do not agree (a record that is revoked or retired, or a reason for a status that is active), so the tool cannot decide.")
	}

	value := raw["invalidFrom"]
	invalidFrom, ok := timeOf(value)
	switch {
	case value == nil:
		r.record(invalidFromCheck, "pass", "", "The DID has no invalid-from time.")
	case !ok:
		r.record(invalidFromCheck, "unknown", "answer_unreadable", "The gateway answer gives an invalid-from time that the tool cannot read, so the tool cannot decide.")
	case invalidFrom <= atMS:
		r.record(invalidFromCheck, "fail", "invalid_from", "The invalid-from time "+*r.StatusAtTime.InvalidFrom+" is at or before the time of the signature. A signature at or after it is invalid.")
	default:
		r.record(invalidFromCheck, "pass", "", "The invalid-from time "+*r.StatusAtTime.InvalidFrom+" is after the time of the signature. A signature before it stays valid.")
	}
}
