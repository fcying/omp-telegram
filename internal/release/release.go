// Package release checks published bridge versions without downloading assets.
package release

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
)

const URL = "https://github.com/fcying/omp-telegram/releases/"

var stableTag = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func IsStable(tag string) bool {
	return stableTag.MatchString(tag)
}

// Newer compares two stable tags. Compare canonical decimal components by
// length first, then lexically, without converting to machine-sized integers.
func Newer(latest, current string) bool {
	for current != "" {
		a, restA, _ := strings.Cut(latest, ".")
		b, restB, _ := strings.Cut(current, ".")
		if len(a) != len(b) {
			return len(a) > len(b)
		}
		if a != b {
			return a > b
		}
		latest, current = restA, restB
	}
	return false
}

// Latest reads only GitHub's redirect. Neither the release page nor a URL
// supplied by the caller or returned in Location is fetched.
func Latest(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, URL+"latest", nil)
	if err != nil {
		return "", err
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		return "", errors.New("cannot check the latest release on GitHub; check network access")
	}
	defer resp.Body.Close()
	location, err := resp.Location()
	if err != nil || resp.StatusCode != http.StatusFound {
		return "", errors.New("expected the latest release redirect from GitHub")
	}
	tag, ok := strings.CutPrefix(location.String(), URL+"tag/")
	if !ok || !IsStable(tag) {
		return "", errors.New("invalid latest release tag")
	}
	return tag, nil
}
