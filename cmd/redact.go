// Copyright (c) 2026 PGSTY
//
// This file is part of the Silo object storage client.
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package cmd

// Fail-closed credential redaction for --debug traces, admin trace output,
// command errors, and JSON/report output.
//
// Three rules:
//  1. An Authorization-style value keeps only its scheme token.
//  2. A header is treated as secret when its name contains a credential
//     fragment or when supplied via --custom-header.
//  3. Server-controlled text (response bodies, error messages, trace fields) is
//     swept for known literal secrets before and after credential-shape
//     matching so broad regexes never split a known secret and leave a suffix.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/minio/cli"
	"github.com/minio/mc/pkg/httptracer"
	"github.com/pgsty/silo-pkg/v3/console"
)

const (
	// redactedMarker replaces every secret removed from output.
	redactedMarker = "**REDACTED**"

	// Secrets at or above secretRegistrySubstringAt match anywhere; shorter
	// secrets (>= secretRegistryMinLen) match only on whole-token boundaries.
	secretRegistryMinLen      = 3
	secretRegistrySubstringAt = 8
)

var (
	// Leading scheme token of an Authorization value ("AWS4-HMAC-SHA256", "AWS", "Basic", "Bearer", ...).
	traceAuthSchemeRegexp = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_` + "`" + `|~-]+`)

	secretHeaderFragments   = []string{"cookie", "token", "secret", "password", "credential", "key", "auth", "encryption-context"}
	secretQueryFragments    = []string{"token", "sig", "credential", "secret", "password", "auth", "key"}
	secretKeyValueFragments = []string{"secret", "password", "token", "passwd", "credential", "private_key", "api_key", "apikey"}

	// S3 listing query parameters whose names contain "key" or "token" but never carry secrets.
	listingQueryParams = map[string]struct{}{
		"max-keys": {}, "key-marker": {}, "continuation-token": {},
		"next-key-marker": {}, "next-continuation-token": {}, "start-after": {},
	}

	// Values that turn up under secret-named keys without being secrets (e.g. auth_token=off).
	secretPlaceholders = map[string]struct{}{
		"on": {}, "off": {}, "true": {}, "false": {}, "yes": {}, "no": {},
		"none": {}, "null": {}, "nil": {}, "auto": {}, "default": {}, "empty": {},
		"enable": {}, "enabled": {}, "disable": {}, "disabled": {},
		"required": {}, "optional": {}, "unset": {},
	}

	// Credential shapes in free text; anchored so ordinary prose survives intact.
	traceTextShapes = []struct {
		pattern     *regexp.Regexp
		replacement string
		accept      func(groups []string) bool
	}{
		// Whole SigV4 header echoed into text: scheme followed on the same line by Credential=.
		{pattern: regexp.MustCompile(`\bAWS4-HMAC-SHA256\b[^\n"'<>]*?\bCredential=[^\n"'<>]*`), replacement: "AWS4-HMAC-SHA256 " + redactedMarker},
		// Individual SigV4 fields on their own.
		{pattern: regexp.MustCompile(`\bCredential=[^,\s"'<>]+`), replacement: "Credential=" + redactedMarker},
		{pattern: regexp.MustCompile(`\bSignedHeaders=[^,\s"'<>]+`), replacement: "SignedHeaders=" + redactedMarker},
		{pattern: regexp.MustCompile(`\bSignature=[^,\s"'<>&]+`), replacement: "Signature=" + redactedMarker},
		// SigV2: "AWS <access-key-id>:<base64 HMAC-SHA1>".
		{pattern: regexp.MustCompile(`\bAWS [^\s:"'<>]+:[A-Za-z0-9+/]{20,}={0,2}`), replacement: "AWS " + redactedMarker},
		// Scheme-prefixed tokens when the payload looks like a token rather than prose.
		{pattern: regexp.MustCompile(`\b((?i:Bearer|Basic|Negotiate|NTLM)|Digest|Token) ([^\s"'<>,]+)`), replacement: "$1 " + redactedMarker, accept: func(groups []string) bool { return looksLikeCredentialPayload(groups[2]) }},
		// Credential-bearing URL query parameters matched by name fragment.
		{pattern: regexp.MustCompile(`([?&]([^=&\s"'<>]*(?i:token|sig|credential|secret|password|auth|key)[^=&\s"'<>]*)=)[^&\s"'<>]+`), replacement: "${1}" + redactedMarker, accept: func(groups []string) bool { return !isListingQueryParam(groups[2]) }},
	}

	// Credential assignments embedded inside a DSN/connection string or URL query.
	embeddedSecretRegexps = []*regexp.Regexp{
		regexp.MustCompile(`(?i)(?:^|[\s;,])(password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|secret[_-]?key|client[_-]?secret|private[_-]?key)=("[^"]*"|'[^']*'|[^\s]+)`),
		regexp.MustCompile(`(?i)[?&](password|passwd|pwd|secret|token|api[_-]?key|access[_-]?key|secret[_-]?key|client[_-]?secret|private[_-]?key)=([^\s&]+)`),
	}
)

// httpDebugTracer traces HTTP requests and responses for --debug with
// credentials removed regardless of signature version (v2 or v4).
type httpDebugTracer struct{}

func newHTTPDebugTracer() httptracer.HTTPTracer { return httpDebugTracer{} }

func (httpDebugTracer) Request(req *http.Request) error {
	reqTrace, err := httputil.DumpRequestOut(redactRequestForTrace(req), false)
	if err != nil {
		return err
	}
	console.Debug(string(reqTrace))
	return nil
}

func (httpDebugTracer) Response(resp *http.Response) error {
	respTrace, err := dumpResponseForTrace(resp)
	if err != nil {
		return err
	}
	console.Debug(string(respTrace))
	if resp.TLS != nil {
		printTLSCertInfo(resp.TLS)
	}
	return nil
}

// --- Secret registry ---

type registeredSecret struct {
	raw     string
	escaped string // JSON-escaped form when it differs from raw
}

var (
	secretRegistryMu  sync.RWMutex
	secretRegistry    []registeredSecret
	secretRegistrySet map[string]struct{}
)

func jsonEscapedSecret(secret string) string {
	if encoded, err := json.Marshal(secret); err == nil {
		if escaped := string(encoded[1 : len(encoded)-1]); escaped != secret {
			return escaped
		}
	}
	return ""
}

func isSecretPlaceholder(value string) bool {
	_, ok := secretPlaceholders[strings.ToLower(value)]
	return ok
}

// registerSecret records credential material so scrubKnownSecrets can remove
// it from any later output. Empty, very short and placeholder values are ignored.
func registerSecret(values ...string) {
	secretRegistryMu.Lock()
	defer secretRegistryMu.Unlock()
	if secretRegistrySet == nil {
		secretRegistrySet = make(map[string]struct{})
	}
	for _, value := range values {
		if len(value) < secretRegistryMinLen || value == redactedMarker || isSecretPlaceholder(value) {
			continue
		}
		if _, exists := secretRegistrySet[value]; exists {
			continue
		}
		secretRegistrySet[value] = struct{}{}
		secretRegistry = append(secretRegistry, registeredSecret{
			raw:     value,
			escaped: jsonEscapedSecret(value),
		})
	}
}

func registerAuthorizationSecrets(value string) {
	registerSecret(authorizationSecretValues(value)...)
}

func registerSecretFlags(ctx *cli.Context, names ...string) {
	for _, name := range names {
		registerSecret(ctx.String(name), ctx.GlobalString(name))
	}
}

func registerTierSecretFlags(ctx *cli.Context) {
	registerSecretFlags(ctx, "secret-key", "account-key", "az-sp-client-secret", "api-key", "ldap-password")
}

// registerKeyValueSecrets registers secret key=value arguments and embedded
// credentials (DSNs, URLs with userinfo), returning redacted copies for errors.
func registerKeyValueSecrets(args []string) []string {
	redacted := make([]string, 0, len(args))
	for _, arg := range args {
		key, value, ok := strings.Cut(arg, "=")
		if ok && isSecretKeyValueName(key) {
			registerSecret(strings.Trim(value, `"'`), value)
			redacted = append(redacted, key+"="+redactedMarker)
			continue
		}
		if embedded := embeddedSecrets(value); len(embedded) > 0 {
			registerSecret(embedded...)
			masked := arg
			for _, secret := range embedded {
				if len(secret) >= secretRegistryMinLen && !isSecretPlaceholder(secret) {
					masked = strings.ReplaceAll(masked, secret, redactedMarker)
				}
			}
			redacted = append(redacted, masked)
			continue
		}
		redacted = append(redacted, arg)
	}
	return redacted
}

// registerCredentialsJSON registers a credentials document (e.g. GCS service
// account key): the raw text, secret-named fields, and its base64 form.
func registerCredentialsJSON(data []byte) {
	registerSecret(strings.TrimSpace(string(data)), string(data), base64.StdEncoding.EncodeToString(data))
	var fields map[string]any
	if json.Unmarshal(data, &fields) == nil {
		for name, value := range fields {
			if text, ok := value.(string); ok && isSecretKeyValueName(name) {
				registerSecret(text)
			}
		}
	}
}

func resetSecretRegistryForTest() {
	secretRegistryMu.Lock()
	defer secretRegistryMu.Unlock()
	secretRegistry = nil
	secretRegistrySet = nil
}

// --- Name/value classification & extraction ---

func containsAnyFragment(name string, fragments []string) bool {
	lower := strings.ToLower(name)
	for _, fragment := range fragments {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

func isListingQueryParam(name string) bool {
	_, ok := listingQueryParams[strings.ToLower(name)]
	return ok
}

func isSecretHeaderName(name string) bool {
	return containsAnyFragment(name, secretHeaderFragments)
}

func isCustomHeaderName(name string) bool {
	if len(globalCustomHeader) == 0 {
		return false
	}
	_, ok := globalCustomHeader[http.CanonicalHeaderKey(name)]
	return ok
}

func isSecretQueryParam(name string) bool {
	return !isListingQueryParam(name) && containsAnyFragment(name, secretQueryFragments)
}

func isSecretKeyValueName(key string) bool {
	return containsAnyFragment(key, secretKeyValueFragments)
}

func looksLikeCredentialPayload(payload string) bool {
	if len(payload) < 8 {
		return false
	}
	for i, r := range payload {
		switch {
		case r >= '0' && r <= '9', strings.ContainsRune("+/=._~-", r):
			return true
		case r >= 'A' && r <= 'Z' && i > 0:
			return true
		}
	}
	return false
}

// embeddedSecrets returns URL userinfo passwords (decoded and raw) and
// password=/token= assignments embedded inside composite values such as DSNs.
func embeddedSecrets(value string) []string {
	var secrets []string
	if parsed, err := url.Parse(value); err == nil && parsed.User != nil {
		if password, ok := parsed.User.Password(); ok {
			secrets = append(secrets, password)
			if raw := rawURLPassword(value); raw != "" {
				secrets = append(secrets, raw)
			}
		}
	}
	for _, pattern := range embeddedSecretRegexps {
		for _, match := range pattern.FindAllStringSubmatch(value, -1) {
			secret := strings.Trim(match[2], `"'`)
			if strings.EqualFold(secret, match[1]) {
				continue
			}
			secrets = append(secrets, secret)
			if match[2] == secret {
				if i := strings.IndexAny(secret, ";,"); i > 0 {
					secrets = append(secrets, secret[:i])
				}
			}
		}
	}
	return secrets
}

// rawURLPassword returns the password of a URL's userinfo without decoding.
func rawURLPassword(value string) string {
	_, rest, ok := strings.Cut(value, "://")
	if !ok {
		return ""
	}
	if end := strings.IndexAny(rest, "/?#"); end >= 0 {
		rest = rest[:end]
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return ""
	}
	_, password, ok := strings.Cut(rest[:at], ":")
	if !ok {
		return ""
	}
	return password
}

// authorizationSecretValues returns every echoable part of an Authorization value.
func authorizationSecretValues(value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	secrets := []string{value}
	for _, field := range strings.Split(value, ",") {
		field = strings.TrimPrefix(strings.TrimSpace(field), "AWS4-HMAC-SHA256 ")
		if name, fieldValue, ok := strings.Cut(field, "="); ok && fieldValue != "" {
			switch name {
			case "Credential":
				secrets = append(secrets, fieldValue)
				if key, _, ok := strings.Cut(fieldValue, "/"); ok && key != "" {
					secrets = append(secrets, key)
				}
			case "Signature":
				secrets = append(secrets, fieldValue)
			}
		}
	}
	if rest, ok := strings.CutPrefix(value, "AWS "); ok {
		if key, signature, ok := strings.Cut(rest, ":"); ok {
			secrets = append(secrets, key, signature)
		}
	}
	if scheme, payload, ok := strings.Cut(value, " "); ok {
		if payload = strings.TrimSpace(payload); payload != "" {
			secrets = append(secrets, payload)
			if strings.EqualFold(scheme, "Basic") {
				if decoded, err := base64.StdEncoding.DecodeString(payload); err == nil {
					secrets = append(secrets, string(decoded))
					if _, password, ok := strings.Cut(string(decoded), ":"); ok {
						secrets = append(secrets, password)
					}
				}
			}
		}
	}
	return secrets
}

func headerSecretValues(header http.Header) []string {
	var secrets []string
	for name, values := range header {
		if !isSecretHeaderName(name) && !isCustomHeaderName(name) {
			continue
		}
		for _, value := range values {
			secrets = append(secrets, authorizationSecretValues(value)...)
		}
	}
	return secrets
}

func requestSecretValues(req *http.Request) []string {
	if req == nil {
		return nil
	}
	secrets := append(headerSecretValues(req.Header), headerSecretValues(req.Trailer)...)
	if req.URL != nil {
		if req.URL.User != nil {
			secrets = append(secrets, req.URL.User.Username())
			if password, ok := req.URL.User.Password(); ok {
				secrets = append(secrets, password)
			}
		}
		if req.URL.RawQuery != "" {
			for name, values := range req.URL.Query() {
				if isSecretQueryParam(name) {
					secrets = append(secrets, values...)
				}
			}
		}
	}
	return secrets
}

// --- Header, URL, and HTTP trace redaction ---

func redactAuthorization(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	scheme := traceAuthSchemeRegexp.FindString(value)
	if scheme == "" || scheme == value {
		return redactedMarker
	}
	return scheme + " " + redactedMarker
}

func redactHeaderValues(name string, values []string) []string {
	if !isSecretHeaderName(name) && !isCustomHeaderName(name) {
		return values
	}
	switch http.CanonicalHeaderKey(name) {
	case "Authorization", "Proxy-Authorization":
		redacted := make([]string, len(values))
		for i, value := range values {
			redacted[i] = redactAuthorization(value)
		}
		return redacted
	}
	return []string{redactedMarker}
}

// redactHeader removes credential material from a cloned header map in place,
// handling every header value including redirect targets in Location.
func redactHeader(header http.Header) {
	for name, values := range header {
		// Custom or secret-named headers are fully redacted first, Location included.
		values = redactHeaderValues(name, values)
		if http.CanonicalHeaderKey(name) == "Location" {
			out := make([]string, len(values))
			for i, value := range values {
				out[i] = redactURLString(value)
			}
			values = out
		}
		header[name] = values
	}
}

// redactHeaderMap returns a redacted copy of header without modifying the input.
func redactHeaderMap(header map[string][]string) map[string][]string {
	if header == nil {
		return nil
	}
	cloned := http.Header(header).Clone()
	redactHeader(cloned)
	return cloned
}

// redactURL rewrites userinfo and secret query parameters in place.
func redactURL(u *url.URL) {
	if u == nil {
		return
	}
	if u.User != nil {
		u.User = url.User(redactedMarker)
	}
	u.Fragment, u.RawFragment = "", ""
	if u.RawQuery == "" {
		return
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		u.RawQuery = redactedMarker
		return
	}
	changed := false
	for name := range query {
		if isSecretQueryParam(name) {
			query.Set(name, redactedMarker)
			changed = true
		}
	}
	if changed {
		u.RawQuery = query.Encode()
	}
}

// redactURLString redacts a URL string; unparseable URLs are withheld whole.
func redactURLString(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return redactedMarker
	}
	redactURL(parsed)
	return strings.ReplaceAll(parsed.String(), url.PathEscape(redactedMarker), redactedMarker)
}

// redactCredentialURL removes userinfo from raw URL text (including 3-part
// key:secret:token forms, secrets containing "/", and malformed URLs).
func redactCredentialURL(rawURL string) string {
	prefix, rest := "", rawURL
	if i := strings.Index(rawURL, "://"); i >= 0 {
		prefix, rest = rawURL[:i+3], rawURL[i+3:]
	}
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return rawURL
	}
	return prefix + redactedMarker + "@" + rest[at+1:]
}

func cloneAndRedactHeader(header http.Header) http.Header {
	cloned := header.Clone()
	if cloned == nil {
		return http.Header{}
	}
	redactHeader(cloned)
	return cloned
}

// redactRequestForTrace returns a redacted shallow copy of req without mutating it.
func redactRequestForTrace(req *http.Request) *http.Request {
	redacted := *req
	redacted.Header = cloneAndRedactHeader(req.Header)
	if req.Trailer != nil {
		redacted.Trailer = cloneAndRedactHeader(req.Trailer)
	}
	if req.URL != nil {
		clonedURL := *req.URL
		redactURL(&clonedURL)
		redacted.URL = &clonedURL
	}
	return &redacted
}

// dumpResponseForTrace renders resp for --debug with credentials removed.
// Bodies are dumped only on non-2xx responses and restored on resp.Body.
func dumpResponseForTrace(resp *http.Response) ([]byte, error) {
	withBody := resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices

	var body []byte
	if withBody && resp.Body != nil {
		var err error
		if body, err = io.ReadAll(resp.Body); err != nil {
			return nil, err
		}
		if err = resp.Body.Close(); err != nil {
			return nil, err
		}
		resp.Body = io.NopCloser(bytes.NewReader(body))
	}

	redacted := *resp
	redacted.Header = cloneAndRedactHeader(resp.Header)
	if resp.Trailer != nil {
		redacted.Trailer = cloneAndRedactHeader(resp.Trailer)
	}
	if withBody {
		redacted.Body = io.NopCloser(bytes.NewReader(body))
	}

	dump, err := httputil.DumpResponse(&redacted, withBody)
	if err != nil {
		return nil, err
	}
	return []byte(scrubText(string(dump), requestSecretValues(resp.Request)...)), nil
}

// --- Text and structured JSON scrubbing ---

func scrubCredentialText(text string) string {
	for _, shape := range traceTextShapes {
		if shape.accept == nil {
			text = shape.pattern.ReplaceAllString(text, shape.replacement)
			continue
		}
		pattern, replacement, accept := shape.pattern, shape.replacement, shape.accept
		text = pattern.ReplaceAllStringFunc(text, func(match string) string {
			groups := pattern.FindStringSubmatch(match)
			if len(groups) < 3 || !accept(groups) {
				return match
			}
			return pattern.ReplaceAllString(match, replacement)
		})
	}
	return text
}

func isTokenBoundary(text string, i int) bool {
	if i < 0 || i >= len(text) {
		return true
	}
	c := text[i]
	isWord := c == '_' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	return !isWord
}

func appendOccurrences(spans [][2]int, text, secret string) [][2]int {
	whole := len(secret) >= secretRegistrySubstringAt
	for from := 0; from <= len(text); {
		i := strings.Index(text[from:], secret)
		if i < 0 {
			return spans
		}
		start := from + i
		end := start + len(secret)
		if whole || (isTokenBoundary(text, start-1) && isTokenBoundary(text, end)) {
			spans = append(spans, [2]int{start, end})
		}
		from = start + 1
	}
	return spans
}

func replaceAllSecrets(text string, extra []string) string {
	secretRegistryMu.RLock()
	registered := append([]registeredSecret(nil), secretRegistry...)
	secretRegistryMu.RUnlock()

	var spans [][2]int
	for _, s := range registered {
		spans = appendOccurrences(spans, text, s.raw)
		if s.escaped != "" {
			spans = appendOccurrences(spans, text, s.escaped)
		}
	}
	for _, secret := range extra {
		if len(secret) < secretRegistryMinLen || secret == redactedMarker {
			continue
		}
		spans = appendOccurrences(spans, text, secret)
		if escaped := jsonEscapedSecret(secret); escaped != "" {
			spans = appendOccurrences(spans, text, escaped)
		}
	}
	if len(spans) == 0 {
		return text
	}

	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	var out strings.Builder
	cursor := 0
	for i := 0; i < len(spans); {
		start, end := spans[i][0], spans[i][1]
		j := i + 1
		for j < len(spans) && spans[j][0] <= end {
			end = max(end, spans[j][1])
			j++
		}
		if start >= cursor {
			out.WriteString(text[cursor:start])
			out.WriteString(redactedMarker)
			cursor = end
		}
		i = j
	}
	out.WriteString(text[cursor:])
	return out.String()
}

// scrubKnownSecrets replaces every registered secret in text.
func scrubKnownSecrets(text string) string {
	return replaceAllSecrets(text, nil)
}

// scrubText removes known literal secrets (registered + extra) before and after
// sweeping credential shapes.
func scrubText(text string, extra ...string) string {
	text = replaceAllSecrets(text, extra)
	text = scrubCredentialText(text)
	return replaceAllSecrets(text, extra)
}

// scrubSecretsFromOutput prepares text for the terminal or a file.
func scrubSecretsFromOutput(text string) string {
	return scrubText(text)
}

func scrubJSONValue(v any) any {
	switch value := v.(type) {
	case string:
		return scrubSecretsFromOutput(value)
	case json.Number:
		// RawMessage keeps the literal number for both encoding/json and colorjson.
		return json.RawMessage(value)
	case []any:
		for i := range value {
			value[i] = scrubJSONValue(value[i])
		}
		return value
	case map[string]any:
		for key := range value {
			value[key] = scrubJSONValue(value[key])
		}
		return value
	default:
		return v
	}
}

func scrubJSONStruct(v any) (any, error) {
	encoded, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var decoded any
	dec := json.NewDecoder(bytes.NewReader(encoded))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return nil, err
	}
	return scrubJSONValue(decoded), nil
}

// scrubJSONOutput renders v as indented JSON with every string leaf scrubbed
// while preserving object keys and numeric precision.
func scrubJSONOutput(v any) (string, error) {
	scrubbed, err := scrubJSONStruct(v)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetIndent("", " ")
	if err := encoder.Encode(scrubbed); err != nil {
		return "", err
	}
	return strings.TrimRight(out.String(), "\n"), nil
}
