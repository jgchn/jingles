package main

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// The keys of jingles.env (jingles.env.example says what each is).
var (
	requiredKeys = []string{"NAMESPACE", "IMAGE", "RUNTIME_IMAGE", "STORAGE_CLASS", "GITHUB_USER", "REPOS", "GITHUB_TOKEN",
		"GITHUB_READ_TOKEN", "LITELLM_KEY", "LITELLM_BASE_URL", "LITELLM_IP", "LITELLM_PORT",
		"DEPS_EGRESS_CIDRS", "TIMEZONE"}
	optionalKeys = []string{"GITHUB_PUBLIC_TOKEN", "LITELLM_MODEL_ALIAS", "POSTING", "CI_APPROVER_MODE",
		"DISABLE_AGENTS", "ISSUES_BACKFILL", "ALERT_SINK", "SLACK_WEBHOOK_URL", "ALERT_ISSUE", "GITHUB_ALERTS_TOKEN",
		"SLACK_DIGEST_WEBHOOK_URL", "DNS_NAMESPACE", "ADAPTER_MEMORY", "ADAPTER_EGRESS_CIDRS"}
	// Keys of the Python deploy's jingles.env that mean nothing here: ignored with a
	// note, so a copied file still renders.
	retiredKeys = map[string]string{
		"SLACK_MODE":                "alerts go to a Slack workflow webhook (SLACK_WEBHOOK_URL) or a GitHub issue",
		"SLACK_BOT_TOKEN":           "the Slack app is gone until the Slack bot agent",
		"SLACK_APP_TOKEN":           "the Slack app is gone until the Slack bot agent",
		"SLACK_DM_USER":             "the Slack app is gone until the Slack bot agent",
		"SLACK_TEAM_CHANNEL":        "the Slack app is gone until the Slack bot agent",
		"CONTROL_ISSUE":             "the control issue is dropped",
		"CLAUDE_CONFIG_REPO":        "agent files deploy as ConfigMaps from config/agents/",
		"CLAUDE_CONFIG_REF":         "agent files deploy as ConfigMaps from config/agents/",
		"STATUS_PAGE_HOST":          "the status page is gone",
		"ALLOWED_USER":              "the status page is gone",
		"IDENTITY_HEADER":           "the status page is gone",
		"OAUTH_PROXY_COOKIE_SECRET": "the status page is gone",
		"PYTHON_PVC":                "the cutover import is gone",
	}
	// Python switches whose meaning is now a grant: ignoring one would turn an agent
	// on, so they are refused.
	switchKeys = map[string]string{
		"FIXER":       "pr-fixer",
		"ASSIGNER":    "pr-assigner",
		"CI_APPROVER": "pr-ci-approver (CI_APPROVER=auto is CI_APPROVER_MODE=auto)",
	}
)

// values are jingles.env after checking.
type values struct {
	env                         map[string]string
	namespace, storageClass     string
	dnsNamespace                string // of the cluster DNS pods, for the DNS egress rules
	imageName, imageTag, digest string // one of tag and digest
	runtimeImage                imageRef
	adapterMemory               map[string]quantity // by adapter
	adapterCIDRs                []string
	repos                       []string
	litellmCIDR                 string
	litellmPort                 int
	depsCIDRs                   []string
	posting, ciApproverMode     string
	issuesBackfill              bool
	alertSink                   string
	slackDigest                 bool // SLACK_DIGEST_WEBHOOK_URL is set: daily-digest is on
	disabled                    []string
}

func (v *values) get(k string) string { return v.env[k] }

// parseEnv reads KEY=value lines without evaluating anything in them.
func parseEnv(text string) (map[string]string, []string, error) {
	env := map[string]string{}
	var notes []string
	known := slices.Concat(requiredKeys, optionalKeys)
	sc := bufio.NewScanner(strings.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, val, ok := strings.Cut(line, "=")
		if !ok {
			return nil, nil, fmt.Errorf("line %d: expected KEY=value", n)
		}
		if why, ok := retiredKeys[k]; ok {
			notes = append(notes, fmt.Sprintf("ignoring %s: %s; delete it", k, why))
			continue
		}
		if agent, ok := switchKeys[k]; ok {
			return nil, nil, fmt.Errorf("line %d: %s is gone: an agent runs when config/agents/grants/ grants it; "+
				"to keep %s off, list it in DISABLE_AGENTS", n, k, agent)
		}
		if !slices.Contains(known, k) {
			return nil, nil, fmt.Errorf("line %d: unknown key %q", n, k)
		}
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		env[k] = val
	}
	return env, notes, sc.Err()
}

var (
	dnsLabelRE     = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	dnsSubdomainRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
	shaTagRE       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestRE       = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	agentNameRE    = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	loginRE        = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
)

const imageHint = "pin registry/repo:<full 40-character commit sha> or registry/repo@sha256:<digest>"

// check validates env. Errors never include a secret value.
func check(env map[string]string) (*values, error) {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }
	var missing []string
	for _, k := range requiredKeys {
		if env[k] == "" {
			missing = append(missing, k)
		}
	}
	for k, val := range env {
		if strings.Contains(val, "REPLACE_ME") {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, fmt.Errorf("fill in these values:\n  %s", strings.Join(slices.Compact(missing), "\n  "))
	}
	v := &values{env: env, namespace: env["NAMESPACE"], storageClass: env["STORAGE_CLASS"]}
	if !dnsLabelRE.MatchString(v.namespace) {
		bad("NAMESPACE %q is not a namespace name", v.namespace)
	}
	v.dnsNamespace = cmp.Or(env["DNS_NAMESPACE"], baseDNSNamespace)
	if !dnsLabelRE.MatchString(v.dnsNamespace) {
		bad("DNS_NAMESPACE %q is not a namespace name", v.dnsNamespace)
	}
	if !loginRE.MatchString(env["GITHUB_USER"]) {
		bad("GITHUB_USER %q is not a GitHub login", env["GITHUB_USER"])
	}
	if !dnsSubdomainRE.MatchString(v.storageClass) {
		bad("STORAGE_CLASS %q is not a StorageClass name", v.storageClass)
	}
	// Only immutable images: a new push can't change a running deploy, and
	// IfNotPresent is safe.
	img, err := parseImage("IMAGE", env["IMAGE"])
	if err != nil {
		errs = append(errs, err)
	}
	v.imageName, v.imageTag, v.digest = img.name, img.tag, img.digest
	if v.runtimeImage, err = parseImage("RUNTIME_IMAGE", env["RUNTIME_IMAGE"]); err != nil {
		errs = append(errs, err)
	}
	for _, r := range strings.Split(env["REPOS"], ",") {
		if r = strings.TrimSpace(r); r != "" {
			v.repos = append(v.repos, r)
		}
	}
	if u, err := url.Parse(env["LITELLM_BASE_URL"]); err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		bad("LITELLM_BASE_URL must be an http(s) URL")
	}
	v.litellmCIDR = env["LITELLM_IP"]
	if !strings.Contains(v.litellmCIDR, "/") {
		if ip := net.ParseIP(v.litellmCIDR); ip == nil {
			bad("LITELLM_IP %q is not an IP or CIDR", v.litellmCIDR)
		} else if ip.To4() != nil {
			v.litellmCIDR += "/32"
		} else {
			v.litellmCIDR += "/128"
		}
	} else if _, _, err := net.ParseCIDR(v.litellmCIDR); err != nil {
		bad("LITELLM_IP %q is not an IP or CIDR", v.litellmCIDR)
	}
	port, err := strconv.Atoi(env["LITELLM_PORT"])
	if err != nil || port < 1 || port > 65535 {
		bad("LITELLM_PORT must be a port number")
	}
	v.litellmPort = port
	if v.depsCIDRs, err = cidrs(env, "DEPS_EGRESS_CIDRS"); err != nil {
		errs = append(errs, err)
	} else if len(v.depsCIDRs) == 0 {
		bad("DEPS_EGRESS_CIDRS must list at least one CIDR")
	}

	if v.adapterCIDRs, err = cidrs(env, "ADAPTER_EGRESS_CIDRS"); err != nil {
		errs = append(errs, err)
	}
	if len(v.adapterCIDRs) == 0 {
		v.adapterCIDRs = []string{"0.0.0.0/0", "::/0"}
	}
	if v.adapterMemory, err = adapterMemory(env["ADAPTER_MEMORY"]); err != nil {
		errs = append(errs, err)
	}

	v.posting = oneOf(env, "POSTING", "manual", []string{"manual", "auto"}, &errs)
	v.ciApproverMode = oneOf(env, "CI_APPROVER_MODE", "suggest", []string{"suggest", "auto"}, &errs)
	v.issuesBackfill = oneOf(env, "ISSUES_BACKFILL", "true", []string{"true", "false"}, &errs) == "true"
	v.alertSink = oneOf(env, "ALERT_SINK", "slack", []string{"slack", "github", "none"}, &errs)
	switch v.alertSink {
	case "slack":
		// Never echo the URL: it is a credential.
		if !strings.HasPrefix(env["SLACK_WEBHOOK_URL"], "https://hooks.slack.com/") {
			bad("ALERT_SINK=slack needs SLACK_WEBHOOK_URL, starting with https://hooks.slack.com/")
		}
	case "github":
		if env["ALERT_ISSUE"] == "" || env["GITHUB_ALERTS_TOKEN"] == "" {
			bad("ALERT_SINK=github needs ALERT_ISSUE and GITHUB_ALERTS_TOKEN")
		}
	}
	if u := env["SLACK_DIGEST_WEBHOOK_URL"]; u != "" {
		v.slackDigest = true
		if !strings.HasPrefix(u, "https://hooks.slack.com/") {
			bad("SLACK_DIGEST_WEBHOOK_URL must start with https://hooks.slack.com/")
		}
	}
	for _, a := range strings.Split(env["DISABLE_AGENTS"], ",") {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		if !agentNameRE.MatchString(a) {
			bad("DISABLE_AGENTS: %q is not an agent name", a)
		}
		v.disabled = append(v.disabled, a)
	}
	return v, errors.Join(errs...)
}

// imageRef is an image pinned by a commit sha tag or a digest.
type imageRef struct{ name, tag, digest string }

func parseImage(key, image string) (imageRef, error) {
	var r imageRef
	if name, d, ok := strings.Cut(image, "@"); ok {
		r.name, r.digest = name, d
		if !digestRE.MatchString(d) {
			return r, fmt.Errorf("%s has a bad digest; %s", key, imageHint)
		}
	} else if i := strings.LastIndex(image, ":"); i > 0 && !strings.Contains(image[i:], "/") {
		r.name, r.tag = image[:i], image[i+1:]
		if !shaTagRE.MatchString(r.tag) {
			return r, fmt.Errorf("%s tag %q is not a commit sha; %s", key, r.tag, imageHint)
		}
	} else {
		return r, fmt.Errorf("%s has no tag or digest; %s", key, imageHint)
	}
	if !strings.Contains(r.name, "/") {
		return r, fmt.Errorf("%s must name a registry and repository; %s", key, imageHint)
	}
	return r, nil
}

// cidrs is env[key], a comma-separated list of CIDRs.
func cidrs(env map[string]string, key string) ([]string, error) {
	var out []string
	for _, c := range strings.Split(env[key], ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(c); err != nil {
			return nil, fmt.Errorf("%s: %q is not a CIDR (add /32 or /128)", key, c)
		}
		out = append(out, c)
	}
	return out, nil
}

var quantityRE = regexp.MustCompile(`^[1-9][0-9]*(Mi|Gi)$`)

// adapterMemory reads ADAPTER_MEMORY: adapter=request/limit pairs, such as
// github=768Mi/1536Mi, comma-separated.
func adapterMemory(s string) (map[string]quantity, error) {
	out := map[string]quantity{}
	for _, pair := range strings.Split(s, ",") {
		if pair = strings.TrimSpace(pair); pair == "" {
			continue
		}
		name, q, _ := strings.Cut(pair, "=")
		req, lim, _ := strings.Cut(q, "/")
		if !agentNameRE.MatchString(name) || !quantityRE.MatchString(req) || !quantityRE.MatchString(lim) {
			return nil, fmt.Errorf("ADAPTER_MEMORY: want adapter=request/limit, such as github=768Mi/1536Mi, got %q", pair)
		}
		out[name] = quantity{req, lim}
	}
	return out, nil
}

func oneOf(env map[string]string, key, def string, allowed []string, errs *[]error) string {
	val := env[key]
	if val == "" {
		return def
	}
	if !slices.Contains(allowed, val) {
		*errs = append(*errs, fmt.Errorf("%s must be one of %s", key, strings.Join(allowed, ", ")))
	}
	return val
}
