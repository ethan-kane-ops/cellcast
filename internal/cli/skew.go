package cli

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/ethan-kane-ops/cellcast/internal/version"
)

// warnOnSkew writes one warning when the hub that answered is a different
// major or minor release from this client.
//
// A warning and never an error: a request both sides understand still works,
// and refusing it would turn a cosmetic drift into an outage. What the warning
// buys is the explanation for the next symptom, an InvalidRequest or a field
// that silently comes back empty.
func (c *Client) warnOnSkew(resp *http.Response) {
	hub := resp.Header.Get(version.Header)
	if !skewed(c.version, hub) {
		return
	}
	c.skewOnce.Do(func() {
		_, _ = fmt.Fprintf(c.warn,
			"warning: cellcast client %s and hub %s are different releases; requests may fail or lose fields until they match\n",
			c.version, hub)
	})
}

// skewed reports whether two versions differ in major or minor. A version
// that does not parse, such as "dev" or a bare commit hash, is never skewed:
// nobody running a local build wants to be told about it on every call.
func skewed(client, hub string) bool {
	cMaj, cMin, ok := majorMinor(client)
	if !ok {
		return false
	}
	hMaj, hMin, ok := majorMinor(hub)
	if !ok {
		return false
	}
	return cMaj != hMaj || cMin != hMin
}

// majorMinor reads the first two numbers of a version as `git describe` stamps
// it: v0.5.0, v0.5.0-rc.1, v0.5.0-3-gabc1234-dirty.
func majorMinor(v string) (int, int, bool) {
	rest, ok := strings.CutPrefix(v, "v")
	if !ok {
		return 0, 0, false
	}
	parts := strings.SplitN(rest, ".", 3)
	if len(parts) < 3 {
		return 0, 0, false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, 0, false
	}
	minor, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, 0, false
	}
	return major, minor, true
}
