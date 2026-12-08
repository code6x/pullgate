package firstparty

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/plugin"
	"github.com/code6x/pullgate/internal/source"
	"github.com/code6x/pullgate/internal/verify"
)

func TestMainRunsVerifyGH(t *testing.T) {
	SetVersion("9.9.9")
	req := `{"contract":"verifier","contract_version":1,"op":"describe","plugin_id":"code6x.pullgate/verify-gh"}`
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"verify-gh", plugin.Describe}, strings.NewReader(req), &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var d plugin.Description
	if err := json.Unmarshal(out.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.ID != verify.GH || d.Version != "9.9.9" || d.Contract != verify.Type {
		t.Fatalf("describe = %+v", d)
	}
}

func TestMainRefusesAnUnknownPlugin(t *testing.T) {
	var out, errOut bytes.Buffer
	for _, args := range [][]string{{"verify-evil", "describe"}, {"verify-gh"}, {}} {
		if code := Main(context.Background(), args, strings.NewReader(""), &out, &errOut); code != 64 {
			t.Errorf("%v: exit %d, want 64", args, code)
		}
	}
	// A sink request to the verifier is refused.
	req := `{"contract":"sink","contract_version":1,"op":"describe"}`
	if code := Main(context.Background(), []string{"verify-gh", "describe"}, strings.NewReader(req), &out, &errOut); code == 0 {
		t.Error("a sink request was served by verify-gh")
	}
}

func TestMainRunsSourceGitHub(t *testing.T) {
	SetVersion("9.9.9")
	req := `{"contract":"source","contract_version":1,"op":"describe","plugin_id":"code6x.pullgate/source-github"}`
	var out, errOut bytes.Buffer
	if code := Main(context.Background(), []string{"source-github", plugin.Describe}, strings.NewReader(req), &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var d plugin.Description
	if err := json.Unmarshal(out.Bytes(), &d); err != nil {
		t.Fatal(err)
	}
	if d.ID != source.GitHub || d.Version != "9.9.9" || d.Contract != source.Type || !d.Has(source.OpFetch) {
		t.Fatalf("describe = %+v", d)
	}
	// A verifier request to the source is refused.
	req = `{"contract":"verifier","contract_version":1,"op":"describe"}`
	if code := Main(context.Background(), []string{"source-github", "describe"}, strings.NewReader(req), &out, &errOut); code == 0 {
		t.Error("a verifier request was served by source-github")
	}
}
