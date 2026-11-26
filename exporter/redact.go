package exporter

import "strings"

const (
	redactedMarker = "[REDACTED]"
	// cmdlineTruncSuffix is appended when the maxEnvironBytes ceiling cuts the
	// token list. It is short and contains no secret material.
	cmdlineTruncSuffix = "[TRUNCATED]"
)

// RedactCmdline returns cmdline with credential-bearing arguments replaced by
// "[REDACTED]". It is for the JSON API boundary only; the /metrics cmdline
// label keeps its own contract (prefix + salted fingerprint, no redaction).
//
// It fails closed: the value of --key=value, --key value, -p<value>, -p value
// and KEY=value is hidden whenever the key matches IsSecretKey or an operator
// substring (already normalized), a "Bearer"/"Basic" or "Authorization:"
// argument hides what follows, and any token IsSecretValue recognises is
// hidden wherever it appears. A token longer than maxEnvironValueLen is
// replaced whole by environTruncMarker (an over-long token is a secret signal,
// see environTruncMarker) and the result is bounded by maxEnvironBytes.
// The function is idempotent.
func RedactCmdline(cmdline string, extraSubstrings []string) string {
	toks := strings.Fields(sanitizeLabelValue(cmdline))
	out := make([]string, 0, len(toks))
	size := 0
	hideNext := false

	for _, tok := range toks {
		var res string
		switch {
		case hideNext && isAuthScheme(tok):
			// "Authorization: Bearer <cred>": keep the scheme, hide the cred.
			res = tok
		case hideNext && !strings.HasPrefix(tok, "--"):
			res = redactedMarker
			hideNext = false
		default:
			res, hideNext = redactCmdToken(tok, extraSubstrings)
		}
		if len(res) > maxEnvironValueLen {
			res = environTruncMarker(res)
		}
		if size+len(res)+1 > maxEnvironBytes-len(cmdlineTruncSuffix)-1 {
			out = append(out, cmdlineTruncSuffix)
			break
		}
		size += len(res) + 1
		out = append(out, res)
	}
	return strings.Join(out, " ")
}

// redactCmdToken redacts one token and reports whether the following token
// is a credential value that must be hidden too.
func redactCmdToken(tok string, extra []string) (string, bool) {
	lower := strings.ToLower(tok)
	switch {
	case lower == "authorization:" || isAuthScheme(lower):
		return tok, true
	case strings.HasPrefix(lower, "authorization:"):
		return tok[:len("authorization:")] + redactedMarker, false
	}

	if i := strings.IndexByte(tok, '='); i > 0 {
		key, val := tok[:i], tok[i+1:]
		if isSecretCmdKey(key, extra) || IsSecretValue(val) {
			return key + "=" + redactedMarker, false
		}
		return tok, false
	}

	if IsSecretValue(tok) {
		return redactedMarker, false
	}

	// -p<value> (mysql style) and "-p value"; "--"-prefixed names never match.
	if strings.HasPrefix(tok, "-p") && !strings.HasPrefix(tok, "--") {
		if tok == "-p" {
			return tok, true
		}
		return "-p" + redactedMarker, false
	}

	if strings.HasPrefix(tok, "-") && isSecretCmdKey(tok, extra) {
		return tok, true
	}
	return tok, false
}

func isSecretCmdKey(key string, extra []string) bool {
	key = strings.TrimLeft(key, "-")
	return IsSecretKey(key) || keyMatchesAny(key, extra)
}

func isAuthScheme(tok string) bool {
	t := strings.ToLower(tok)
	return t == "bearer" || t == "basic"
}
