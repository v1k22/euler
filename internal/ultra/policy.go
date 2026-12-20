package ultra

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	policyFileName            = "policies.json"
	policyDefaultEffort       = "high"
	policyDefaultMaxSessions  = 32
	policyDefaultCompactToken = 128_000
	policyMinCompactTokens    = 1_000
	policyMaxCompactTokens    = 10_000_000
	policyMaxSessionsLimit    = 100_000
)

var (
	policyDefaultRoles = []string{"leader", "senior", "junior", "router", "memory", "compaction"}

	policyAllowedFields = map[string]struct{}{
		"models":         {},
		"effort":         {},
		"projects":       {},
		"hosts":          {},
		"max_sessions":   {},
		"compact_tokens": {},
	}

	policyValidEfforts = map[string]struct{}{
		"off":    {},
		"low":    {},
		"medium": {},
		"high":   {},
		"xhigh":  {},
		"max":    {},
	}

	policySecretKeyPatterns = []string{
		"api_key",
		"apikey",
		"secret",
		"password",
		"passwd",
		"credential",
		"private_key",
		"privatekey",
		"access_key",
		"accesskey",
		"auth_token",
		"bearer",
		"authorization",
		"cookie",
		"ssh_key",
		"token",
	}

	policySecretValuePatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bbearer\s+\S+`),
		regexp.MustCompile(`(?i)\bbasic\s+[A-Za-z0-9+/=]{8,}`),
		regexp.MustCompile(`(?i)-----\s*BEGIN\s+[A-Z0-9\s]*PRIVATE KEY\s*-----`),
		regexp.MustCompile(`\bsk-(?:ant-|proj-|live-|test-)?[A-Za-z0-9_-]{12,}\b`),
		regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`),
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
		regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
		regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}\b`),
		regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{10,}\b`),
		regexp.MustCompile(`(?i)://[^/\s:@]+:[^/\s@]+@`),
		regexp.MustCompile(`(?i)\b(?:api_key|apikey|secret|password|passwd|access_token|auth_token)\s*[:=]\s*\S+`),
	}
)

type rawPolicy struct {
	Models        map[string]string `json:"models"`
	Effort        *string           `json:"effort"`
	Projects      map[string]string `json:"projects"`
	Hosts         []string          `json:"hosts"`
	MaxSessions   *int              `json:"max_sessions"`
	CompactTokens *int              `json:"compact_tokens"`
}

func defaultPolicy() Policy {
	models := make(map[string]string, len(policyDefaultRoles))
	for _, role := range policyDefaultRoles {
		models[role] = DefaultModel
	}
	return Policy{
		Models:        models,
		Effort:        policyDefaultEffort,
		Projects:      make(map[string]string),
		Hosts:         []string{},
		MaxSessions:   policyDefaultMaxSessions,
		CompactTokens: policyDefaultCompactToken,
	}
}

// LoadPolicy loads optional policies.json from dir, merges sensible defaults,
// and validates thresholds, project paths, hosts, and absence of secret material.
func LoadPolicy(dir string) (Policy, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return Policy{}, errors.New("ultra policy: directory path is required")
	}

	p := defaultPolicy()
	path := filepath.Join(dir, policyFileName)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return p, nil
		}
		return Policy{}, fmt.Errorf("ultra policy: read %s: %w", path, err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return p, nil
	}

	// Inspect raw JSON object first to catch secret keys and unknown fields cleanly.
	var generic map[string]any
	if err := decodeStrictJSON(data, &generic); err != nil {
		return Policy{}, fmt.Errorf("ultra policy: parse %s: %w", path, err)
	}
	if generic == nil {
		return Policy{}, fmt.Errorf("ultra policy: %s must contain a JSON object", path)
	}
	for k := range generic {
		if _, ok := policyAllowedFields[k]; !ok {
			if looksLikeSecretKey(k) {
				return Policy{}, fmt.Errorf("ultra policy: secret material key %q is not allowed in %s", k, policyFileName)
			}
			return Policy{}, fmt.Errorf("ultra policy: unknown field %q in %s", k, policyFileName)
		}
	}

	var raw rawPolicy
	if err := decodeStrictJSON(data, &raw); err != nil {
		return Policy{}, fmt.Errorf("ultra policy: decode %s: %w", path, err)
	}

	// Merge and validate models.
	for role, model := range raw.Models {
		normRole := strings.ToLower(strings.TrimSpace(role))
		normModel := strings.TrimSpace(model)
		if normRole == "" {
			return Policy{}, errors.New("ultra policy: model role name cannot be empty")
		}
		if hasControlOrWhitespace(normRole) {
			return Policy{}, fmt.Errorf("ultra policy: invalid model role %q", role)
		}
		if looksLikeSecretKey(normRole) {
			return Policy{}, fmt.Errorf("ultra policy: secret material key %q is not allowed in models", role)
		}
		if normModel == "" {
			return Policy{}, fmt.Errorf("ultra policy: model for role %q cannot be empty", normRole)
		}
		if hasControlOrNewline(normModel) || strings.ContainsAny(normModel, " \t") {
			return Policy{}, fmt.Errorf("ultra policy: invalid model %q for role %q", model, normRole)
		}
		if err := rejectSecretValue("models."+normRole, normModel); err != nil {
			return Policy{}, err
		}
		p.Models[normRole] = normModel
	}

	// Validate effort.
	if raw.Effort != nil {
		effort := strings.ToLower(strings.TrimSpace(*raw.Effort))
		if err := rejectSecretValue("effort", effort); err != nil {
			return Policy{}, err
		}
		if _, ok := policyValidEfforts[effort]; !ok {
			return Policy{}, fmt.Errorf("ultra policy: invalid effort %q (valid: off, low, medium, high, xhigh, max)", *raw.Effort)
		}
		p.Effort = effort
	}

	// Validate and normalize project paths (must be absolute).
	for name, projPath := range raw.Projects {
		normName := strings.TrimSpace(name)
		if normName == "" {
			return Policy{}, errors.New("ultra policy: project name cannot be empty")
		}
		if hasControlOrNewline(normName) {
			return Policy{}, fmt.Errorf("ultra policy: invalid project name %q", name)
		}
		if err := rejectSecretValue("projects."+normName, normName); err != nil {
			return Policy{}, err
		}

		normPath := strings.TrimSpace(projPath)
		if normPath == "" {
			return Policy{}, fmt.Errorf("ultra policy: project %q path cannot be empty", normName)
		}
		if hasControlOrNewline(normPath) {
			return Policy{}, fmt.Errorf("ultra policy: project %q path contains invalid control characters", normName)
		}
		if err := rejectSecretValue("projects."+normName, normPath); err != nil {
			return Policy{}, err
		}
		if !filepath.IsAbs(normPath) {
			return Policy{}, fmt.Errorf("ultra policy: project %q path %q must be an absolute path", normName, projPath)
		}
		p.Projects[normName] = filepath.Clean(normPath)
	}

	// Validate and deduplicate named hosts.
	if len(raw.Hosts) > 0 {
		seen := make(map[string]struct{}, len(raw.Hosts))
		hosts := make([]string, 0, len(raw.Hosts))
		for i, h := range raw.Hosts {
			normHost := strings.TrimSpace(h)
			if normHost == "" {
				return Policy{}, fmt.Errorf("ultra policy: hosts[%d] cannot be empty", i)
			}
			if hasControlOrWhitespace(normHost) {
				return Policy{}, fmt.Errorf("ultra policy: invalid host %q", h)
			}
			if err := rejectSecretValue(fmt.Sprintf("hosts[%d]", i), normHost); err != nil {
				return Policy{}, err
			}
			if _, dup := seen[normHost]; dup {
				continue
			}
			seen[normHost] = struct{}{}
			hosts = append(hosts, normHost)
		}
		p.Hosts = hosts
	}

	// Validate thresholds.
	if raw.MaxSessions != nil {
		if *raw.MaxSessions < 1 || *raw.MaxSessions > policyMaxSessionsLimit {
			return Policy{}, fmt.Errorf("ultra policy: max_sessions must be between 1 and %d (got %d)", policyMaxSessionsLimit, *raw.MaxSessions)
		}
		p.MaxSessions = *raw.MaxSessions
	}
	if raw.CompactTokens != nil {
		if *raw.CompactTokens < policyMinCompactTokens || *raw.CompactTokens > policyMaxCompactTokens {
			return Policy{}, fmt.Errorf("ultra policy: compact_tokens must be between %d and %d (got %d)", policyMinCompactTokens, policyMaxCompactTokens, *raw.CompactTokens)
		}
		p.CompactTokens = *raw.CompactTokens
	}

	return p, nil
}

func decodeStrictJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("unexpected trailing data after JSON object")
	}
	return nil
}

func looksLikeSecretKey(k string) bool {
	norm := strings.ToLower(strings.TrimSpace(k))
	norm = strings.ReplaceAll(norm, "-", "_")
	for _, pat := range policySecretKeyPatterns {
		if strings.Contains(norm, pat) {
			return true
		}
	}
	return false
}

func rejectSecretValue(field, val string) error {
	for _, re := range policySecretValuePatterns {
		if re.MatchString(val) {
			return fmt.Errorf("ultra policy: secret material is not allowed in %s", field)
		}
	}
	return nil
}

func hasControlOrNewline(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func hasControlOrWhitespace(s string) bool {
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
