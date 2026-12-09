package newsletter

import (
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// ponytail: regex over <a href> / <img src> instead of a DOM parser (PHP uses DOMDocument), so the
// rest of the markup is kept byte for byte. Unquoted attribute values are not touched.
var (
	anchorHref = regexp.MustCompile(`(?is)(<a\b[^>]*?\bhref\s*=\s*)(?:"([^"]*)"|'([^']*)')`)
	imageSrc   = regexp.MustCompile(`(?is)<img\b[^>]*?\bsrc\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	decoder    = strings.NewReplacer("&quot;", `"`, "&#39;", "'", "&lt;", "<", "&gt;", ">", "&amp;", "&")
	encoder    = strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;")
)

func isHTTP(u string) bool {
	lower := strings.ToLower(u)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

// attribute is the decoded value of a double- or single-quoted capture pair starting at first.
func attribute(html string, match []int, first int) string {
	for _, group := range []int{first, first + 1} {
		if match[2*group] >= 0 {
			return decoder.Replace(html[match[2*group]:match[2*group+1]])
		}
	}
	return ""
}

// ExtractURLs returns the unique http(s) URLs of every <a href> then every <img src>, in
// document order.
func ExtractURLs(html string) []string {
	var urls []string
	add := func(u string) {
		if isHTTP(u) && !slices.Contains(urls, u) {
			urls = append(urls, u)
		}
	}
	for _, m := range anchorHref.FindAllStringSubmatchIndex(html, -1) {
		add(attribute(html, m, 2))
	}
	for _, m := range imageSrc.FindAllStringSubmatchIndex(html, -1) {
		add(attribute(html, m, 1))
	}
	return urls
}

// AppendUTM merges utm_source=newsletter, utm_medium=email and utm_campaign (when not empty) into
// the URL's query string; existing UTM keys are replaced, the order and the fragment are kept.
func AppendUTM(rawURL, campaign string) string {
	rest, fragment, hasFragment := strings.Cut(rawURL, "#")
	base, query, _ := strings.Cut(rest, "?")
	var keys, values []string
	set := func(key, value string) {
		if i := slices.Index(keys, key); i >= 0 {
			values[i] = value
			return
		}
		keys, values = append(keys, key), append(values, value)
	}
	for pair := range strings.SplitSeq(query, "&") {
		if pair == "" {
			continue
		}
		key, value, _ := strings.Cut(pair, "=")
		key, _ = url.QueryUnescape(key)
		value, _ = url.QueryUnescape(value)
		set(key, value)
	}
	set("utm_source", "newsletter")
	set("utm_medium", "email")
	if campaign != "" {
		set("utm_campaign", campaign)
	}
	var b strings.Builder
	b.WriteString(base + "?")
	for i, key := range keys {
		if i > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(key) + "=" + url.QueryEscape(values[i]))
	}
	if hasFragment {
		b.WriteString("#" + fragment)
	}
	return b.String()
}

// AppendUTMToLinks passes every http(s) <a href> of html through [AppendUTM].
func AppendUTMToLinks(html, campaign string) string {
	var b strings.Builder
	last := 0
	for _, m := range anchorHref.FindAllStringSubmatchIndex(html, -1) {
		href := attribute(html, m, 2)
		if !isHTTP(href) {
			continue
		}
		b.WriteString(html[last:m[0]])
		b.WriteString(html[m[2]:m[3]] + `"` + encoder.Replace(AppendUTM(href, campaign)) + `"`)
		last = m[1]
	}
	b.WriteString(html[last:])
	return b.String()
}
