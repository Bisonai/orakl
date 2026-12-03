package loginit

import (
	"net/url"
	"reflect"
	"regexp"
	"strings"

	"github.com/rs/zerolog"
)

const redacted = "***"

var (
	urlPattern = regexp.MustCompile(`(?:https?|wss?|redis|postgres(?:ql)?)://[^\s"'\\<>]+`)
	// a path segment that looks like a credential: long, no separators but - and _
	tokenSegment = regexp.MustCompile(`^[A-Za-z0-9_-]{20,}$`)
	digit        = regexp.MustCompile(`[0-9]`)
	address      = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	secretParam  = regexp.MustCompile(`(?i)(key|token|secret|password|passwd|signature)`)
)

// RedactURLs masks credentials in the URLs of s: userinfo, key-like path
// segments (RPC providers put the API key in the path) and key-like query
// parameters. Host and the rest of the URL are kept.
func RedactURLs(s string) string {
	return urlPattern.ReplaceAllStringFunc(s, redactURL)
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		// not parseable: keep the scheme only
		return raw[:strings.Index(raw, "://")+3] + redacted
	}
	scheme, rest, _ := strings.Cut(raw, "://")
	end := strings.IndexAny(rest, "/?#")
	if end < 0 {
		end = len(rest)
	}
	host, tail := rest[:end], rest[end:]
	if i := strings.LastIndex(host, "@"); u.User != nil && i >= 0 {
		host = redacted + host[i:]
	}
	tail, fragment, hasFragment := strings.Cut(tail, "#")
	path, query, hasQuery := strings.Cut(tail, "?")

	segments := strings.Split(path, "/")
	for i, seg := range segments {
		// trailing punctuation belongs to the sentence, e.g. `Post "…/<key>":`
		core := strings.TrimRight(seg, ".,:;)]}")
		if tokenSegment.MatchString(core) && digit.MatchString(core) && !address.MatchString(core) {
			segments[i] = redacted + seg[len(core):]
		}
	}
	out := scheme + "://" + host + strings.Join(segments, "/")
	if hasQuery {
		params := strings.Split(query, "&")
		for i, p := range params {
			if name, _, ok := strings.Cut(p, "="); ok && secretParam.MatchString(name) {
				params[i] = name + "=" + redacted
			}
		}
		out += "?" + strings.Join(params, "&")
	}
	if hasFragment {
		out += "#" + fragment
	}
	return out
}

// redactError is the zerolog.ErrorMarshalFunc: errors of net/http and the
// chain clients carry the full request URL.
func redactError(err error) any {
	if err == nil {
		return nil
	}
	if _, ok := err.(zerolog.LogObjectMarshaler); ok {
		return err
	}
	// zerolog skips nil pointers in an error interface
	if v := reflect.ValueOf(err); v.Kind() == reflect.Pointer && v.IsNil() {
		return err
	}
	return RedactURLs(err.Error())
}
