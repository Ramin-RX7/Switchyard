package switchyard

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
)

// PathRewriteRule replaces a prefix or a whole path matched by a regular
// expression. Set exactly one matcher. A non-nil empty Replacement strips a
// prefix, or rewrites a regex match to "/".
type PathRewriteRule struct {
	Prefix      string  `json:"prefix"`
	Regex       string  `json:"regex"`
	Replacement *string `json:"replacement"`
}

// PathRewriter transforms the path of a request before it is sent upstream.
// The escaped path must represent the decoded path. Return both inputs
// unchanged when no rewrite applies. Implementations must be concurrency-safe.
type PathRewriter interface {
	RewritePath(path, escapedPath string) (newPath, newEscapedPath string)
}

// RulePathRewriter is the default PathRewriter built from a location's rules.
// It applies the first matching rule to the original path.
type RulePathRewriter struct {
	rules []compiledPathRewrite
}

type compiledPathRewrite struct {
	prefix      string
	re          *regexp.Regexp
	replacement string
	parts       []rewritePart
}

type rewritePart struct {
	literal string
	group   int
}

func compilePathRewriter(configs []PathRewriteRule) (*RulePathRewriter, error) {
	rewriter := &RulePathRewriter{rules: make([]compiledPathRewrite, 0, len(configs))}
	for i, cfg := range configs {
		rule, err := compilePathRewrite(cfg)
		if err != nil {
			return nil, fmt.Errorf("rewrite[%d]: %w", i, err)
		}
		rewriter.rules = append(rewriter.rules, rule)
	}
	return rewriter, nil
}

func compilePathRewrite(cfg PathRewriteRule) (compiledPathRewrite, error) {
	var rule compiledPathRewrite
	if (cfg.Prefix == "") == (cfg.Regex == "") {
		return rule, fmt.Errorf("set exactly one non-empty prefix or regex")
	}
	if cfg.Replacement == nil {
		return rule, fmt.Errorf("replacement is required")
	}
	replacement := *cfg.Replacement
	if replacement != "" && !validRewritePath(replacement) {
		return rule, fmt.Errorf("replacement must start with / and contain no query, fragment, or control characters")
	}
	if cfg.Prefix != "" {
		if !validRewritePath(cfg.Prefix) {
			return rule, fmt.Errorf("prefix must start with / and contain no query, fragment, or control characters")
		}
		rule.prefix = cfg.Prefix
		rule.replacement = (&url.URL{Path: replacement}).EscapedPath()
		return rule, nil
	}
	pattern, err := syntax.Parse(cfg.Regex, syntax.Perl)
	if err != nil {
		return rule, fmt.Errorf("invalid regex: %w", err)
	}
	// Anchor the parsed pattern so its syntax cannot affect the outer anchors.
	re, err := regexp.Compile(`\A(?:` + pattern.String() + `)\z`)
	if err != nil {
		return rule, fmt.Errorf("invalid regex: %w", err)
	}
	parts, err := compileRewriteParts(re, replacement)
	if err != nil {
		return rule, err
	}
	rule.re, rule.parts = re, parts
	return rule, nil
}

func validRewritePath(path string) bool {
	return strings.HasPrefix(path, "/") && !strings.ContainsAny(path, "?#") &&
		strings.IndexFunc(path, func(r rune) bool { return r < ' ' || r == 127 }) < 0
}

var rewriteReference = regexp.MustCompile(`\$\$|\$[0-9]+|\$\{[A-Za-z_0-9]+\}`)

func compileRewriteParts(re *regexp.Regexp, replacement string) ([]rewritePart, error) {
	var parts []rewritePart
	last := 0
	for _, match := range rewriteReference.FindAllStringIndex(replacement, -1) {
		literal := replacement[last:match[0]]
		if strings.Contains(literal, "$") {
			return nil, fmt.Errorf("invalid replacement reference (use $1, ${name}, or $$)")
		}
		parts = append(parts, rewritePart{literal: (&url.URL{Path: literal}).EscapedPath(), group: -1})
		ref := replacement[match[0]:match[1]]
		if ref == "$$" {
			parts = append(parts, rewritePart{literal: "$", group: -1})
		} else {
			name := strings.Trim(ref[1:], "{}")
			group, err := strconv.Atoi(name)
			if err != nil {
				group = re.SubexpIndex(name)
			}
			if group < 0 || group > re.NumSubexp() {
				return nil, fmt.Errorf("unknown replacement reference %q", ref)
			}
			parts = append(parts, rewritePart{group: group})
		}
		last = match[1]
	}
	literal := replacement[last:]
	if strings.Contains(literal, "$") {
		return nil, fmt.Errorf("invalid replacement reference (use $1, ${name}, or $$)")
	}
	return append(parts, rewritePart{literal: (&url.URL{Path: literal}).EscapedPath(), group: -1}), nil
}

func (rw *RulePathRewriter) RewritePath(path, escapedPath string) (string, string) {
	for _, rule := range rw.rules {
		var rewritten string
		if rule.re != nil {
			groups := rule.re.FindStringSubmatchIndex(path)
			if groups == nil {
				continue
			}
			rewritten = rule.expand(escapedPath, groups)
		} else {
			end, ok := rewritePrefixEnd(path, escapedPath, rule.prefix)
			if !ok {
				continue
			}
			rewritten = joinRewritePath(rule.replacement, escapedPath[end:])
		}
		if rewritten == "" {
			rewritten = "/"
		}
		// The result consists of escaped literals and whole bytes from EscapedPath.
		decoded, _ := url.PathUnescape(rewritten)
		return decoded, rewritten
	}
	return path, escapedPath
}

// escapedPathOffsets maps decoded byte boundaries to positions in EscapedPath.
func escapedPathOffsets(escapedPath string) []int {
	offsets := make([]int, 0, len(escapedPath)+1)
	for i := 0; i < len(escapedPath); {
		offsets = append(offsets, i)
		if escapedPath[i] == '%' {
			i += 3
		} else {
			i++
		}
	}
	return append(offsets, len(escapedPath))
}

func (rule compiledPathRewrite) expand(escapedPath string, groups []int) string {
	offsets := escapedPathOffsets(escapedPath)
	var result strings.Builder
	for _, part := range rule.parts {
		if part.group < 0 {
			result.WriteString(part.literal)
			continue
		}
		start, end := groups[2*part.group], groups[2*part.group+1]
		if start >= 0 {
			result.WriteString(escapedPath[offsets[start]:offsets[end]])
		}
	}
	return result.String()
}

func rewritePrefixEnd(path, escapedPath, prefix string) (int, bool) {
	end := len(prefix)
	if !strings.HasPrefix(path, prefix) {
		return 0, false
	}
	needsBoundary := end < len(path) && !strings.HasSuffix(prefix, "/")
	if needsBoundary && path[end] != '/' {
		return 0, false
	}
	if path == escapedPath {
		return end, true
	}
	offsets := escapedPathOffsets(escapedPath)
	for i := 0; i < end; i++ {
		if prefix[i] == '/' && escapedPath[offsets[i]] != '/' {
			return 0, false
		}
	}
	return offsets[end], !needsBoundary || escapedPath[offsets[end]] == '/'
}

func joinRewritePath(prefix, suffix string) string {
	if suffix == "" {
		return prefix
	}
	if strings.HasSuffix(prefix, "/") && strings.HasPrefix(suffix, "/") {
		return prefix + suffix[1:]
	}
	if !strings.HasSuffix(prefix, "/") && !strings.HasPrefix(suffix, "/") {
		return prefix + "/" + suffix
	}
	return prefix + suffix
}

type rewriteOriginalKey struct{}

type rewriteOriginal struct {
	request  *http.Request
	snapshot Request
}

func rewriteForwardPath(r *http.Request, req Request, loc *Location) *http.Request {
	if loc == nil || loc.PathRewriter == nil || r.URL.Opaque != "" || !strings.HasPrefix(r.URL.Path, "/") {
		return r
	}
	escaped := r.URL.EscapedPath()
	path, rewritten := loc.PathRewriter.RewritePath(r.URL.Path, escaped)
	if path == r.URL.Path && rewritten == escaped {
		return r
	}
	out := r.WithContext(context.WithValue(r.Context(), rewriteOriginalKey{}, rewriteOriginal{request: r, snapshot: req}))
	target := *r.URL
	target.Path, target.RawPath = path, rewritten
	out.URL = &target
	return out
}
