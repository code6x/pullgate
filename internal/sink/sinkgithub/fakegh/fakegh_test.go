package fakegh

import (
	"fmt"
	"strings"
	"testing"
)

// A failed test prints calls: the token must not show, with any verb.
func TestCallPrintsNoToken(t *testing.T) {
	c := Call{Method: "POST", Path: "/repos/owner/config-repo/deployments", Auth: "Bearer S3CRET", SHA: "abc", Body: map[string]any{"task": "deploy"}}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
		for _, x := range []any{c, &c, []Call{c}} {
			got := fmt.Sprintf(verb, x)
			if strings.Contains(got, "S3CRET") {
				t.Errorf("%s of a %T shows the token", verb, x)
				continue
			}
			if !strings.Contains(got, "POST /repos/owner/config-repo/deployments") || !strings.Contains(got, "deploy]") {
				t.Errorf("%s of a %T: %s", verb, x, got)
			}
		}
	}
}
