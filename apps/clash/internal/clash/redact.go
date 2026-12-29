package clash

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	secretFieldRe = regexp.MustCompile(`(?im)^(\s*(?:secret|password|token|authorization|private-key|uuid|cipher|auth)\s*[:=]\s*).+$`)
	querySecretRe = regexp.MustCompile(`(?i)([?&](?:token|access_token|password|secret|key)=)[^&\s"']+`)
	basicAuthRe   = regexp.MustCompile(`(https?://[^\s"'/:@]+:)[^\s"'@/]+(@)`)
)

// Redact strips known secrets, sensitive fields, query tokens, and URL credentials from text.
func Redact(text string, secrets []string) string {
	val := text
	for _, secret := range secrets {
		if len(secret) >= 6 {
			val = strings.ReplaceAll(val, secret, "***")
		}
	}
	val = secretFieldRe.ReplaceAllString(val, "${1}***")
	val = querySecretRe.ReplaceAllString(val, "${1}***")
	val = basicAuthRe.ReplaceAllString(val, "${1}***${2}")
	return val
}

// MaskURL keeps scheme, host, and path while masking query parameters and fragments.
func MaskURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "***"
	}
	suffix := ""
	if u.RawQuery != "" || u.Fragment != "" {
		suffix = "?***"
	}
	return u.Scheme + "://" + u.Host + u.Path + suffix
}
