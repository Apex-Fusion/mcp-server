package jury

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/blinklabs-io/gouroboros/ledger/common"

	"github.com/Apex-Fusion/mcp-server/hosted/internal/deployment"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/ledger"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/observe"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/outbound"
	p "github.com/Apex-Fusion/mcp-server/hosted/internal/plutus"
	"github.com/Apex-Fusion/mcp-server/hosted/internal/provider"
)

const (
	module1ManifestEnv = "VECTOR_MODULE1_MANIFEST"
	juryManifestsEnv   = "VECTOR_JURY_MANIFESTS"
	module1Format      = "vector-module-deploy/1"
	juryFormat         = "vector-module1-jury-deployment/1"
	manifestLimit      = 1 << 20
	configLoadTimeout  = 60 * time.Second

	juryNotConfigured = "The Module-1 jury is not configured on this server: set " + juryManifestsEnv + " to the jury deployment manifest (a file path or an " +
		"https URL; several are comma-separated, the default deployment first). The manifest is published with the jury deployment " +
		"(Module-1/jury/SPEC.md Section 16)."
	module1NotConfigured = "Module-1 is not configured on this server: set " + module1ManifestEnv + " to the Module-1 deployment manifest (a file path or an https " +
		"URL; on mainnet Module-1/deploy/identity/mainnet/manifest.json of vector-agent-modules)."
)

// ScriptRefSpec identifies the script and its live reference output.
type ScriptRefSpec struct{ Hash, Address, Ref string }

type Module1Protocol struct {
	MinClaimStake, MinChallengeWindow, MaxChallengeWindow, ResolutionDeadline int64
}

type Module1Deployment struct {
	Source, Network, IdentityHash, OracleVKH, RefsTokenPolicy string
	Claim, Challenge                                          ScriptRefSpec
	CrossRefs, Params                                         string
	Protocol                                                  Module1Protocol
}

type JuryDeployment struct {
	ScriptRefSpec
	Source, Network, ParamsCBOR string
	Test                        bool
	Time                        *string
	Params                      JuryParams
}

type juryConfig struct {
	Module1 *Module1Deployment
	Juries  []JuryDeployment
}

type jurySources struct {
	Module1 string
	Juries  []string
}

var (
	manifestHashPattern = regexp.MustCompile(`^[a-f0-9]{56}$`)
	outRefPattern       = regexp.MustCompile(`^[a-f0-9A-F]{64}#(0|[1-9][0-9]{0,5})$`)
	urlSchemePattern    = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*:`)
	drivePathPattern    = regexp.MustCompile(`(?i)^[a-z]:[\\/]`)
)

func jurySourcesFrom(getenv func(string) string) (jurySources, error) {
	s := jurySources{Module1: strings.TrimSpace(getenv(module1ManifestEnv))}
	if list := strings.TrimSpace(getenv(juryManifestsEnv)); list != "" {
		s.Juries = strings.Split(list, ",")
		seen := make(map[string]bool, len(s.Juries))
		for i, v := range s.Juries {
			src := strings.TrimSpace(v)
			if src == "" {
				return jurySources{}, fmt.Errorf("%s has an empty entry: give file paths or https URLs, separated by commas.", juryManifestsEnv)
			}
			if seen[src] {
				return jurySources{}, fmt.Errorf("%s names one manifest twice.", juryManifestsEnv)
			}
			seen[src], s.Juries[i] = true, src
		}
	}
	check := func(v, name string) error {
		if urlSchemePattern.MatchString(v) && !strings.HasPrefix(v, "https://") && !drivePathPattern.MatchString(v) {
			return fmt.Errorf("%s: %.120q is a URL that is not https; give an https URL or a file path.", name, v)
		}
		return nil
	}
	if err := check(s.Module1, module1ManifestEnv); err != nil {
		return jurySources{}, err
	}
	for _, source := range s.Juries {
		if err := check(source, juryManifestsEnv); err != nil {
			return jurySources{}, err
		}
	}
	return s, nil
}

var serverSources = sync.OnceValues(func() (jurySources, error) { return jurySourcesFrom(os.Getenv) })

func readManifest(ctx context.Context, source, what string) (any, error) {
	var raw []byte
	if strings.HasPrefix(source, "https://") {
		status, bytes, err := outbound.Do(ctx, http.MethodGet, source, http.Header{
			"Accept": {"application/json"}, "User-Agent": {"vector-mcp-builder"},
		}, nil, manifestLimit, 20*time.Second)
		if err != nil {
			return nil, fmt.Errorf("%s %s cannot be fetched: %w", what, source, err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("%s %s cannot be fetched: the host answered HTTP %d.", what, source, status)
		}
		raw = bytes
	} else {
		f, err := os.Open(source)
		if err != nil {
			return nil, fmt.Errorf("%s %s cannot be read: %w", what, source, err)
		}
		defer f.Close()
		raw, err = io.ReadAll(io.LimitReader(f, manifestLimit+1))
		if err != nil {
			return nil, fmt.Errorf("%s %s cannot be read: %w", what, source, err)
		}
		if len(raw) > manifestLimit {
			return nil, fmt.Errorf("%s %s exceeds %d bytes.", what, source, manifestLimit)
		}
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("%s %s is not JSON.", what, source)
	}
	return v, nil
}

func manifestJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// manifestReader does not replace a missing or malformed field with a default.
type manifestReader struct{ err error }

func (m *manifestReader) object(v any, field string) map[string]any {
	if m.err != nil {
		return nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		m.err = fmt.Errorf("%s is not a JSON object.", field)
	}
	return obj
}

func (m *manifestReader) hash(v any, field string) string {
	if m.err != nil {
		return ""
	}
	s, _ := v.(string)
	s = strings.ToLower(strings.TrimSpace(s))
	if !manifestHashPattern.MatchString(s) {
		m.err = fmt.Errorf("%s must be 56 hex characters (a 28-byte hash).", field)
	}
	return s
}

func canonicalRef(s string) string {
	s = strings.TrimSpace(s)
	if !outRefPattern.MatchString(s) {
		return ""
	}
	return strings.ToLower(s)
}

func (m *manifestReader) ref(v any, field string) string {
	if m.err != nil {
		return ""
	}
	s, _ := v.(string)
	r := canonicalRef(s)
	if r == "" {
		m.err = fmt.Errorf("%s must be <64 hex characters>#<output index>.", field)
	}
	return r
}

func manifestInteger(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok || f < -maxSafeInteger || f > maxSafeInteger || math.Trunc(f) != f {
		return 0, false
	}
	return int64(f), true
}

func (m *manifestReader) integer(v any, field string) int64 {
	if m.err != nil {
		return 0
	}
	n, ok := manifestInteger(v)
	if !ok || n <= 0 {
		m.err = fmt.Errorf("%s must be a positive whole number.", field)
	}
	return n
}

func scriptAddress(hash string) (string, error) {
	bytes, err := hex.DecodeString(hash)
	if err != nil {
		return "", err
	}
	a, err := common.NewAddressFromParts(common.AddressTypeScriptNone, common.AddressNetworkMainnet, bytes, nil)
	if err != nil {
		return "", err
	}
	return a.String(), nil
}

func (m *manifestReader) script(hashValue, addrValue, ref any, field string) ScriptRefSpec {
	hash := m.hash(hashValue, field+" hash")
	if m.err != nil {
		return ScriptRefSpec{}
	}
	addr, err := scriptAddress(hash)
	if err != nil {
		m.err = err
		return ScriptRefSpec{}
	}
	if addrValue != addr {
		m.err = fmt.Errorf("%s address %s is not %s, the address of the script %s.", field, manifestJSON(addrValue), addr, hash)
		return ScriptRefSpec{}
	}
	return ScriptRefSpec{Hash: hash, Address: addr, Ref: m.ref(ref, field+" reference script")}
}

func module1FromManifest(v any, source string) (Module1Deployment, error) {
	what := fmt.Sprintf("The Module-1 manifest %s (%s)", source, module1ManifestEnv)
	var r manifestReader
	m := r.object(v, what)
	if r.err != nil {
		return Module1Deployment{}, r.err
	}
	if m["format"] != module1Format || m["module"] != "module1" {
		return Module1Deployment{}, fmt.Errorf("%s is not a Module-1 deployment manifest (format %s, module module1).", what, module1Format)
	}
	placeholders, _ := m["placeholders"].([]any)
	if m["not_for_deployment"] == true || len(placeholders) > 0 {
		return Module1Deployment{}, fmt.Errorf("%s is a plan with placeholders, not a deployment.", what)
	}
	if m["mode"] != "oracle" {
		return Module1Deployment{}, fmt.Errorf("%s runs in mode %s: the jury tools work only with a Module-1 deployment in oracle mode (SPEC Section 1).", what, manifestJSON(m["mode"]))
	}
	id := r.object(m["identity"], what+": identity")
	module := r.object(m["module1"], what+": module1")
	hashes := r.object(m["hashes"], what+": hashes")
	addresses := r.object(m["addresses"], what+": addresses")
	pp := r.object(m["protocol_params"], what+": protocol_params")
	if r.err != nil {
		return Module1Deployment{}, r.err
	}
	if pp["oracle_active"] != true {
		return Module1Deployment{}, fmt.Errorf("%s: protocol_params.oracle_active is not true, so its challenges do not wait for the oracle.", what)
	}
	minWindow := r.integer(pp["min_challenge_window"], what+": protocol_params.min_challenge_window")
	maxWindow := r.integer(pp["max_challenge_window"], what+": protocol_params.max_challenge_window")
	if r.err != nil {
		return Module1Deployment{}, r.err
	}
	if minWindow > maxWindow {
		return Module1Deployment{}, fmt.Errorf("%s: min_challenge_window is above max_challenge_window.", what)
	}
	return Module1Deployment{
		Source: source, Network: networkOf(m), IdentityHash: r.hash(id["identity_hash"], what+": identity.identity_hash"),
		OracleVKH: r.hash(module["oracle_vkh"], what+": module1.oracle_vkh"), RefsTokenPolicy: r.hash(module["refs_token_policy"], what+": module1.refs_token_policy"),
		Claim:     r.script(hashes["claim"], addresses["claim"], m["claim_ref"], what+": the claim script"),
		Challenge: r.script(hashes["challenge"], addresses["challenge"], m["challenge_ref"], what+": the challenge script"),
		CrossRefs: r.ref(m["cross_refs_utxo"], what+": cross_refs_utxo"), Params: r.ref(m["params_utxo"], what+": params_utxo"),
		Protocol: Module1Protocol{MinClaimStake: r.integer(pp["min_claim_stake"], what+": protocol_params.min_claim_stake"),
			MinChallengeWindow: minWindow, MaxChallengeWindow: maxWindow, ResolutionDeadline: r.integer(pp["resolution_deadline"], what+": protocol_params.resolution_deadline")},
	}, r.err
}

func networkOf(m map[string]any) string {
	if v, ok := m["network"].(string); ok {
		return v
	}
	return "unknown"
}

func juryFromManifest(v any, source string) (JuryDeployment, error) {
	what := fmt.Sprintf("The jury manifest %s (%s)", source, juryManifestsEnv)
	var r manifestReader
	m := r.object(v, what)
	if r.err != nil {
		return JuryDeployment{}, r.err
	}
	if m["format"] != juryFormat {
		return JuryDeployment{}, fmt.Errorf("%s is not a jury deployment manifest (format %s).", what, juryFormat)
	}
	listed := r.object(m["params"], what+": params")
	if r.err != nil {
		return JuryDeployment{}, r.err
	}
	var extra, missing []string
	for k := range listed {
		if !slices.Contains(juryParamFields[:], k) {
			extra = append(extra, k)
		}
	}
	for _, k := range juryParamFields {
		if _, ok := listed[k]; !ok {
			missing = append(missing, k)
		}
	}
	if len(extra)+len(missing) > 0 {
		slices.Sort(extra)
		join := func(s []string) string {
			if len(s) == 0 {
				return "none"
			}
			return strings.Join(s, ", ")
		}
		return JuryDeployment{}, fmt.Errorf("%s: params must have exactly the 16 JuryParams fields (missing: %s; unknown: %s).", what, join(missing), join(extra))
	}
	paramsCBOR, _ := m["params_cbor"].(string)
	paramsCBOR = strings.ToLower(strings.TrimSpace(paramsCBOR))
	raw, err := hex.DecodeString(paramsCBOR)
	if err != nil {
		return JuryDeployment{}, fmt.Errorf("%s: params_cbor does not decode as JuryParams: decodeJuryParams: cbor: expected hex", what)
	}
	params, err := decodeJuryParams(raw)
	if err != nil {
		return JuryDeployment{}, fmt.Errorf("%s: params_cbor does not decode as JuryParams: %w", what, err)
	}
	for i, value := range [...]string{params.IdentityHash, params.M1Claim, params.M1Challenge} {
		key := juryParamFields[i]
		v, ok := listed[key].(string)
		if !ok || strings.ToLower(v) != value {
			return JuryDeployment{}, fmt.Errorf("%s: params.%s is %s, but params_cbor gives %s.", what, key, manifestJSON(listed[key]), value)
		}
	}
	treasury, _ := listed["treasury"].(string)
	addr, err := p.Address(strings.TrimSpace(treasury))
	if err != nil || !params.Treasury.Equal(addr) {
		where, err := p.Bech32(params.Treasury)
		if err != nil {
			where = "null"
		}
		return JuryDeployment{}, fmt.Errorf("%s: params.treasury is %s, but params_cbor gives %s.", what, manifestJSON(listed["treasury"]), where)
	}
	for i, decoded := range params.numbers() {
		key := juryParamFields[i+4]
		v, ok := manifestInteger(listed[key])
		if !ok || v != decoded {
			return JuryDeployment{}, fmt.Errorf("%s: params.%s is %s, but params_cbor gives %d.", what, key, manifestJSON(listed[key]), decoded)
		}
	}
	if problems := juryParamsProblems(params); len(problems) > 0 {
		return JuryDeployment{}, fmt.Errorf("%s: the parameters break the rules of SPEC Section 3: %s.", what, strings.Join(problems, "; "))
	}
	var at *string
	if v, ok := m["time"].(string); ok {
		at = &v
	}
	return JuryDeployment{ScriptRefSpec: r.script(m["script_hash"], m["address"], m["reference_script"], what+": the jury script"),
		Source: source, Network: networkOf(m), Test: m["test"] == true, Params: params, ParamsCBOR: paramsCBOR, Time: at}, r.err
}

func readScriptRef(ctx context.Context, c *provider.Client, spec ScriptRefSpec, what string) (common.Utxo, error) {
	rows, err := c.ByRef(ctx, []string{spec.Ref})
	if err != nil {
		observe.Fail(ctx)
		return common.Utxo{}, err
	}
	for _, row := range rows {
		if ledger.Ref(row) != spec.Ref {
			continue
		}
		script := row.Output.ScriptRef()
		if script == nil {
			return common.Utxo{}, fmt.Errorf("The %s reference script %s holds no script.", what, spec.Ref)
		}
		if hash := script.Hash().String(); hash != spec.Hash {
			return common.Utxo{}, fmt.Errorf("The %s reference script %s holds script %s, not %s.", what, spec.Ref, hash, spec.Hash)
		}
		return row, nil
	}
	return common.Utxo{}, fmt.Errorf("The %s reference script %s is not an unspent output on the node.", what, spec.Ref)
}

func loadJuryConfig(ctx context.Context, c *provider.Client, s jurySources, identityHash string) (*juryConfig, error) {
	cfg := &juryConfig{Juries: make([]JuryDeployment, 0, len(s.Juries))}
	if s.Module1 != "" {
		v, err := readManifest(ctx, s.Module1, "The Module-1 manifest ("+module1ManifestEnv+")")
		if err != nil {
			return nil, err
		}
		m, err := module1FromManifest(v, s.Module1)
		if err != nil {
			return nil, err
		}
		cfg.Module1 = &m
	}
	for _, source := range s.Juries {
		v, err := readManifest(ctx, source, "The jury manifest ("+juryManifestsEnv+")")
		if err != nil {
			return nil, err
		}
		j, err := juryFromManifest(v, source)
		if err != nil {
			return nil, err
		}
		cfg.Juries = append(cfg.Juries, j)
	}
	m := cfg.Module1
	if identityHash != "" && m != nil && m.IdentityHash != identityHash {
		return nil, fmt.Errorf("The Module-1 manifest %s names the identity registry %s, but this server's identity deployment is %s.", m.Source, m.IdentityHash, identityHash)
	}
	seen := make(map[string]bool, len(cfg.Juries))
	for _, j := range cfg.Juries {
		if identityHash != "" && j.Params.IdentityHash != identityHash {
			return nil, fmt.Errorf("The jury manifest %s names the identity registry %s, but this server's identity deployment is %s.", j.Source, j.Params.IdentityHash, identityHash)
		}
		if m != nil && (j.Params.M1Claim != m.Claim.Hash || j.Params.M1Challenge != m.Challenge.Hash || j.Params.IdentityHash != m.IdentityHash) {
			return nil, fmt.Errorf("The jury manifest %s reads another Module-1 deployment (claim %s, challenge %s) than %s (claim %s, challenge %s).",
				j.Source, j.Params.M1Claim, j.Params.M1Challenge, m.Source, m.Claim.Hash, m.Challenge.Hash)
		}
		if seen[j.Hash] {
			return nil, fmt.Errorf("%s names one jury deployment twice.", juryManifestsEnv)
		}
		seen[j.Hash] = true
	}
	if m != nil {
		if _, err := readScriptRef(ctx, c, m.Claim, "Module-1 claim ("+m.Source+")"); err != nil {
			return nil, err
		}
		if _, err := readScriptRef(ctx, c, m.Challenge, "Module-1 challenge ("+m.Source+")"); err != nil {
			return nil, err
		}
	}
	if err := cfg.checkJuryRefs(ctx, c); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (cfg *juryConfig) checkJuryRefs(ctx context.Context, c *provider.Client) error {
	for _, j := range cfg.Juries {
		if _, err := readScriptRef(ctx, c, j.ScriptRefSpec, "jury ("+j.Source+")"); err != nil {
			return err
		}
	}
	return nil
}

type juryLoad struct {
	done chan struct{}
	cfg  *juryConfig
	err  error
}

type juryConfigCache struct {
	mu      sync.Mutex
	loading *juryLoad
}

var configCache juryConfigCache

func loadConfig(ctx context.Context, c *provider.Client, d *deployment.Deployment) (*juryConfig, error) {
	sources, err := serverSources()
	if err != nil {
		return nil, err
	}
	var identityHash string
	if d != nil {
		identityHash = d.IdentityHash
	}
	return configCache.load(ctx, c, sources, identityHash)
}

func (cache *juryConfigCache) load(ctx context.Context, c *provider.Client, sources jurySources, identityHash string) (*juryConfig, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache.mu.Lock()
	attempt := cache.loading
	if attempt == nil {
		attempt = &juryLoad{done: make(chan struct{})}
		cache.loading = attempt
		go cache.resolve(attempt, c, sources, identityHash)
	}
	cache.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-attempt.done:
		if attempt.err != nil {
			observe.Fail(ctx)
		}
		return attempt.cfg, attempt.err
	}
}

func (cache *juryConfigCache) resolve(attempt *juryLoad, c *provider.Client, sources jurySources, identityHash string) {
	ctx, cancel := context.WithTimeout(context.Background(), configLoadTimeout)
	defer cancel()
	attempt.cfg, attempt.err = loadJuryConfig(ctx, c, sources, identityHash)
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if attempt.err != nil {
		cache.loading = nil
	}
	close(attempt.done)
}

// Ready checks the live references for each configured family. The shared
// config caches the manifests, not the current unspent state of the outputs.
func Ready(ctx context.Context, c *provider.Client, d *deployment.Deployment) (module1, jurors bool, err error) {
	sources, err := serverSources()
	if err != nil || sources.Module1 == "" && len(sources.Juries) == 0 {
		return false, false, err
	}
	cfg, err := loadConfig(ctx, c, d)
	if err != nil {
		return false, false, err
	}
	return cfg.ready(ctx, c)
}

func (cfg *juryConfig) ready(ctx context.Context, c *provider.Client) (module1, jurors bool, err error) {
	var moduleErr, juryErr error
	if m := cfg.Module1; m != nil {
		refs, err := moduleReferences(ctx, c, *m, true)
		moduleErr = err
		if moduleErr == nil {
			cross, params := refs[2].Output.Datum(), refs[3].Output.Datum()
			moduleErr = checkModuleData(*m, cross, params)
		}
		module1 = moduleErr == nil
	}
	if len(cfg.Juries) != 0 {
		juryErr = cfg.checkJuryRefs(ctx, c)
		jurors = juryErr == nil
	}
	return module1, jurors, errors.Join(moduleErr, juryErr)
}

func checkModuleData(m Module1Deployment, cross, params *common.Datum) error {
	var crossData, paramsData p.Data
	if cross != nil {
		crossData = cross.Data
	}
	if params != nil {
		paramsData = params.Data
	}
	fields, err := p.Fields(crossData, 0, 3)
	if err != nil || !fields[0].Equal(p.Bytes(m.Claim.Hash)) || !fields[1].Equal(p.Bytes(m.Challenge.Hash)) {
		return fmt.Errorf("The Module-1 cross_refs output %s does not name the claim and challenge scripts of the manifest.", m.CrossRefs)
	}
	fields, err = p.Fields(paramsData, 0, 17)
	if err != nil || !fields[13].Equal(p.Bool(true)) {
		return fmt.Errorf("The Module-1 params output %s has no valid oracle-mode parameters datum.", m.Params)
	}
	for _, field := range [...]struct {
		index int
		want  int64
	}{
		{0, m.Protocol.MinClaimStake},
		{1, m.Protocol.MinChallengeWindow},
		{2, m.Protocol.MaxChallengeWindow},
		{7, m.Protocol.ResolutionDeadline},
	} {
		if n, err := p.Number(fields[field.index]); err != nil || n != field.want {
			return fmt.Errorf("The Module-1 params output %s does not match the protocol parameters of the manifest.", m.Params)
		}
	}
	return nil
}

func requireModule1(cfg *juryConfig) (Module1Deployment, error) {
	if cfg.Module1 == nil {
		return Module1Deployment{}, errors.New(module1NotConfigured)
	}
	return *cfg.Module1, nil
}

func juryOf(cfg *juryConfig, selector string) (*JuryDeployment, error) {
	if len(cfg.Juries) == 0 {
		return nil, errors.New(juryNotConfigured)
	}
	v := strings.TrimSpace(selector)
	if v == "" {
		return &cfg.Juries[0], nil
	}
	for i := range cfg.Juries {
		if j := &cfg.Juries[i]; strings.EqualFold(j.Hash, v) || j.Address == v {
			return j, nil
		}
	}
	hashes := make([]string, len(cfg.Juries))
	for i, j := range cfg.Juries {
		hashes[i] = j.Hash
	}
	return nil, fmt.Errorf("This server follows no jury deployment %.120q: it follows %s.", v, strings.Join(hashes, ", "))
}
