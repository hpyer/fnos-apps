package clash

import (
	"net/url"
	"strings"
)

var githubHosts = map[string]bool{
	"github.com":                         true,
	"api.github.com":                     true,
	"raw.githubusercontent.com":          true,
	"gist.github.com":                    true,
	"gist.githubusercontent.com":         true,
	"codeload.github.com":                true,
	"objects.githubusercontent.com":      true,
	"release-assets.githubusercontent.com": true,
}

// NormalizeMirror validates an HTTP(S) mirror URL and ensures a trailing slash.
func NormalizeMirror(value string) string {
	text := strings.TrimSpace(value)
	if text == "" {
		return ""
	}
	u, err := url.Parse(text)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return ""
	}
	p := u.Path
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return u.Scheme + "://" + u.Host + p
}

func isGitHubURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return githubHosts[u.Hostname()]
}

// MirrorGithubURL prefixes a GitHub URL with the configured mirror.
func MirrorGithubURL(rawURL, mirror string) string {
	prefix := NormalizeMirror(mirror)
	if prefix == "" || !isGitHubURL(rawURL) || strings.HasPrefix(rawURL, prefix) {
		return rawURL
	}
	return prefix + rawURL
}

// UnmirrorGithubURL removes a configured mirror prefix from a GitHub URL.
func UnmirrorGithubURL(rawURL, mirror string) string {
	prefix := NormalizeMirror(mirror)
	if prefix == "" || !strings.HasPrefix(rawURL, prefix) {
		return rawURL
	}
	rest := strings.TrimPrefix(rawURL, prefix)
	if isGitHubURL(rest) {
		return rest
	}
	return rawURL
}
