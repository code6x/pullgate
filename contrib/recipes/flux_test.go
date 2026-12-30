//go:build linux

package recipes_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/code6x/pullgate/internal/testgit"
)

// The fakes write each call to FAKE_LOG. The fake kustomize prints the
// file .build.yaml of the folder it builds (the test writes the "built"
// objects there). The fake kubectl prints FAKE_K8S/KIND-NAME.json, or
// KIND-NAME.N.json on its Nth get of that object.
const fakeKustomize = `#!/bin/sh
printf 'kustomize %s\n' "$*" >>"$FAKE_LOG"
for a; do d=$a; done
[ -f "$d/.build.yaml" ] || { echo "Error: build failed" >&2; exit 1; }
cat "$d/.build.yaml"
`

const fakeKubectl = `#!/bin/sh
printf 'kubectl %s\n' "$*" >>"$FAKE_LOG"
while [ $# -gt 0 ]; do
	case "$1" in
	--kubeconfig | --namespace) shift 2 ;;
	--request-timeout=*) shift ;;
	*) break ;;
	esac
done
case "$1" in
patch) [ -z "$FAKE_PATCH_FAIL" ] || { echo "forbidden" >&2; exit 1; } ;;
get)
	f="$FAKE_K8S/$2-$3"
	case "$3" in -*) f="$FAKE_K8S/$2" ;; esac
	n=$(cat "$f.count" 2>/dev/null || echo 0); n=$((n + 1)); echo "$n" >"$f.count"
	if [ -f "$f.$n.json" ]; then cat "$f.$n.json"; elif [ -f "$f.json" ]; then cat "$f.json"; else echo "not found" >&2; exit 1; fi ;;
esac
`

const fakeFlux = `#!/bin/sh
printf 'flux %s\n' "$*" >>"$FAKE_LOG"
[ -z "$FAKE_RECONCILE_FAIL" ] || { echo "reconcile failed" >&2; exit 1; }
`

type fhost struct {
	*host
	k8s      string
	conf     string
	instance string
}

func newFluxHost(t *testing.T, extra string) *fhost {
	t.Helper()
	needPython(t)
	h := &host{t: t, recipe: unpack(t, recipeTarball(t, "flux")), base: testgit.PrivateDir(t), env: map[string]string{}}
	f := &fhost{host: h, k8s: filepath.Join(h.base, "k8s"), conf: filepath.Join(h.base, "etc", "example.kubeconfig")}
	bin := filepath.Join(h.base, "bin")
	for n, body := range map[string]string{"kustomize": fakeKustomize, "kubectl": fakeKubectl, "flux": fakeFlux} {
		write(t, filepath.Join(bin, n), body, 0o755)
	}
	if err := os.MkdirAll(f.k8s, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, f.conf, "apiVersion: v1\nkind: Config\n", 0o600)
	f.instance = filepath.Join(h.base, "etc", "example.toml")
	write(t, f.instance, "host = \"example-host\"\n[repo]\nurl = \"git@git.example.com:owner/config-repo.git\"\n", 0o600)
	h.log = filepath.Join(h.base, "calls.log")
	h.settings = filepath.Join(h.base, "etc", "example", "settings.toml")
	var b strings.Builder
	for _, l := range []string{`kubectl = "` + bin + `/kubectl"`, `flux = "` + bin + `/flux"`, `kustomize = "` + bin + `/kustomize"`,
		`python3 = "` + python + `"`, `kubeconfig = "` + f.conf + `"`, `source = "example-app"`, `kustomizations = ["infra", "apps"]`,
		`path = "clusters/example"`, `health_timeout = 2`, `health_interval = 1`, `instance_config = "` + f.instance + `"`} {
		key, _, _ := strings.Cut(l, " ")
		if !strings.HasPrefix(extra, key+" ") && !strings.Contains(extra, "\n"+key+" ") {
			b.WriteString(l + "\n")
		}
	}
	write(t, h.settings, b.String()+extra, 0o644)
	h.env["FAKE_K8S"] = f.k8s
	return f
}

const kz = "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\n"

// fluxTree is a tree with the kustomization of the settings' path and its
// built objects.
func (f *fhost) fluxTree(kustomization, built string, more map[string]string) string {
	files := map[string]string{"clusters/example/kustomization.yaml": kz + kustomization, "clusters/example/.build.yaml": built}
	for k, v := range more {
		files[k] = v
	}
	return f.tree(files)
}

func deploy(name, image string) string {
	return "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: " + name + "\n  namespace: example\nspec:\n  template:\n    spec:\n      containers:\n      - name: app\n        image: " + image + "\n"
}

func TestFluxCheckRefuses(t *testing.T) {
	t.Parallel()
	good := deploy("web", "example/app@sha256:"+d1)
	cases := []struct {
		name, kust, built string
		more              map[string]string
		want              string
		noBuild           bool
	}{
		{"a remote base", "resources:\n- https://github.com/example/base//app?ref=main\n", good, nil, "is a URL (a remote base)", true},
		{"a remote base without a scheme", "resources:\n- github.com/example/base/app\n", good, nil, "is a URL", true},
		{"a remote base in a sub folder", "resources:\n- ../../base\n", good, map[string]string{"base/kustomization.yaml": kz + "resources:\n- git@git.example.com:owner/repo.git\n"}, "is a URL", true},
		{"an absolute path", "resources:\n- /etc/passwd\n", good, nil, "is an absolute path", true},
		{"a path out of the tree", "resources:\n- ../../../outside.yaml\n", good, nil, "is outside the tree", true},
		{"a symlink out of the tree", "resources:\n- link.yaml\n", good, map[string]string{"clusters/example/link.yaml": "->/etc/hostname"}, "is outside the tree", true},
		{"helmCharts", "helmCharts:\n- name: app\n  repo: https://charts.example.com\n", good, nil, "helmcharts is not allowed", true},
		{"a generator plugin", "generators:\n- gen.yaml\n", good, map[string]string{"clusters/example/gen.yaml": "apiVersion: example.com/v1\nkind: Exec\n"}, "is a plugin", true},
		{"a transformer function", "transformers:\n- |\n  apiVersion: builtin\n  kind: X\n  metadata:\n    annotations:\n      config.kubernetes.io/function: x\n", good, nil, "is a plugin", true},
		{"a remote patch", "patches:\n- path: https://example.com/p.yaml\n", good, nil, "is a URL", true},
		{"a configMapGenerator file out of the tree", "configMapGenerator:\n- name: x\n  files:\n  - k=../../../secret\n", good, nil, "is outside the tree", true},
		{"no kustomization", "", good, map[string]string{"clusters/example/kustomization.yaml": "->nothing"}, "is not a regular file", true},
		{"the build fails", "", "", map[string]string{"clusters/example/.build.yaml": "->missing"}, "kustomize build failed", false},
		{"the gated GitRepository", "", good + "---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: example-app\n  namespace: flux-system\nspec:\n  ref:\n    branch: main\n", nil, "is a gated object of this recipe", false},
		{"a gated Kustomization", "", good + "---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: apps\n  namespace: flux-system\n", nil, "is a gated object of this recipe", false},
		{"a GitRepository on a branch", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\n  namespace: flux-system\nspec:\n  ref:\n    branch: main\n", nil, "follows main, not an exact commit", false},
		{"an OCIRepository with a tag", "", "apiVersion: source.toolkit.fluxcd.io/v1beta2\nkind: OCIRepository\nmetadata:\n  name: o\nspec:\n  ref:\n    tag: latest\n", nil, "has no spec.ref.digest", false},
		{"a Bucket", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: Bucket\nmetadata:\n  name: b\n", nil, "a Bucket source cannot be pinned", false},
		{"a HelmRelease with a range", "", "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h\nspec:\n  chart:\n    spec:\n      chart: app\n      version: \">=1.2.0\"\n", nil, "has no exact chart version", false},
		{"a HelmRelease with ^", "", "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h\nspec:\n  chart:\n    spec:\n      version: ^1.2.0\n", nil, "has no exact chart version", false},
		{"a HelmRelease with *", "", "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h\nspec:\n  chart:\n    spec:\n      version: \"*\"\n", nil, "has no exact chart version", false},
		{"a HelmRelease with 1.x", "", "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h\nspec:\n  chart:\n    spec:\n      version: 1.x\n", nil, "has no exact chart version", false},
		{"a HelmRelease with ~", "", "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h\nspec:\n  chart:\n    spec:\n      version: ~1.2.0\n", nil, "has no exact chart version", false},
		{"a HelmRelease with a chartRef out of the repo", "", "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h\nspec:\n  chartRef:\n    kind: OCIRepository\n    name: elsewhere\n", nil, "is not in the repo", false},
		{"a key in another case", "Resources:\n- https://example.com/x.yaml\n", good, nil, "is a URL", true},
		{"an unknown key", "openAPI:\n  path: https://example.com/s.json\n", good, nil, "openapi is not allowed", true},
		{"a key not known", "fooBar: 1\n", good, nil, "is not known to this recipe", true},
		{"a key twice in two cases", "resources:\n- web.yaml\nRESOURCES:\n- web.yaml\n", good, map[string]string{"clusters/example/web.yaml": good}, "is there twice", true},
		{"a host in another case", "resources:\n- GitHub.com/example/base\n", good, nil, "looks like one to kustomize", true},
		{"a host with a dot and the folder in the tree", "resources:\n- git.example.com/org/repo\n", good, map[string]string{"clusters/example/git.example.com/org/repo/kustomization.yaml": kz}, "looks like one to kustomize", true},
		{"host:path", "resources:\n- github.com:org/repo\n", good, nil, "looks like one to kustomize", true},
		{"user@host:path", "resources:\n- deploy@git.example.com:org/repo\n", good, nil, "looks like one to kustomize", true},
		{"gh: form", "resources:\n- gh:org/repo\n", good, nil, "looks like one to kustomize", true},
		{"a path not in the commit", "resources:\n- missing\n", good, nil, "is not in the commit", true},
		{"a remote patchesJson6902", "patchesJson6902:\n- path: https://example.com/p.yaml\n", good, nil, "is a URL", true},
		{"a builtin PatchTransformer with a URL", "transformers:\n- |\n  apiVersion: builtin\n  kind: PatchTransformer\n  metadata:\n    name: x\n  path: https://example.com/p.yaml\n", good, nil, "is a URL", true},
		{"a builtin with a key in another case", "transformers:\n- |\n  apiVersion: builtin\n  kind: PatchTransformer\n  metadata:\n    name: x\n  Path: https://example.com/p.yaml\n", good, nil, "is a URL", true},
		{"a builtin Helm generator", "generators:\n- |\n  apiVersion: builtin\n  kind: HelmChartInflationGenerator\n  metadata:\n    name: x\n", good, nil, "a builtin this recipe does not allow", true},
		{"a generator folder", "generators:\n- gens\n", good, map[string]string{"clusters/example/gens/kustomization.yaml": kz}, "is a folder", true},
		{"a Kustomization on the gated source", "", good + "---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: k2\n  namespace: flux-system\nspec:\n  path: ./sneaky\n  sourceRef:\n    kind: GitRepository\n    name: example-app\n", nil, "is the gated GitRepository", false},
		{"a Kustomization on a source out of the repo", "", "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: k2\n  namespace: flux-system\nspec:\n  sourceRef:\n    kind: GitRepository\n    name: flux-system\n", nil, "is not in the repo", false},
		{"a HelmRelease on a git source out of the repo", "", "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h\nspec:\n  chart:\n    spec:\n      version: 1.2.3\n      sourceRef:\n        kind: GitRepository\n        name: charts\n", nil, "is not in the repo", false},
		{"an include of a source out of the repo", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\nspec:\n  ref:\n    commit: " + sha1 + "\n  include:\n  - repository:\n      name: elsewhere\n", nil, "is not in the repo", false},
		{"a Flux Operator object", "", "apiVersion: fluxcd.controlplane.io/v1\nkind: ResourceSet\nmetadata:\n  name: r\n", nil, "is not one this recipe knows", false},
		{"a YAML alias", "commonLabels: &a\n  x: y\nnamePrefix: *a\n", good, nil, "uses a YAML alias", true},
		{"a key not ASCII", "re\u017fources:\n- https://example.com/x.yaml\n", good, nil, "is not ASCII", true},
		{"a symlink and then ..", "resources:\n- link/../web.yaml\n", good, map[string]string{"clusters/example/web.yaml": good, "clusters/example/link": "->../other/deep", "clusters/other/deep/x": "", "clusters/other/web.yaml": good}, "goes through a symlink and then ..", true},
		{"a .sourceignore", "", good, map[string]string{"clusters/.sourceignore": "*.yaml\n"}, "Fix: remove the .sourceignore", true},
		{"a variable in a name", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: ${NAME}\n  namespace: flux-system\nspec:\n  ref:\n    commit: " + sha1 + "\n", nil, "has a ${...} variable", false},
		{"a variable in a Flux object", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\nspec:\n  ref:\n    commit: ${SHA}\n", nil, "has a ${...} variable", false},
		{"ssa Ignore", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\n  annotations:\n    kustomize.toolkit.fluxcd.io/ssa: IfNotPresent\nspec:\n  ref:\n    commit: " + sha1 + "\n", nil, "kustomize.toolkit.fluxcd.io/ssa: IfNotPresent", false},
		{"an ExternalArtifact", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: ExternalArtifact\nmetadata:\n  name: e\n", nil, "an ExternalArtifact can change", false},
		{"a sourceRef to another namespace", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\nspec:\n  ref:\n    commit: " + sha1 + "\n---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: k2\nspec:\n  sourceRef:\n    kind: GitRepository\n    name: other\n    namespace: elsewhere\n", nil, "is not in the repo", false},
		{"a SOPS object that is not a Secret", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: looks-fine\nsops:\n  mac: x\n", nil, "is SOPS encrypted, and is not a Secret", false},
		{"a SOPS value in a name", "", "apiVersion: v1\nkind: Secret\nmetadata:\n  name: ENC[AES256_GCM,data:x]\nsops:\n  mac: x\n", nil, "has a SOPS value", false},
		{"a SOPS value in a Flux object", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\nspec:\n  url: ENC[AES256_GCM,data:x]\n  ref:\n    commit: " + sha1 + "\n", nil, "has a SOPS value", false},
		{"an encrypted patch file", "patches:\n- path: p.yaml\n", good, map[string]string{"clusters/example/p.yaml": "- op: add\n  value: ENC[AES256_GCM,data:x]\n"}, "is SOPS encrypted", true},
		{"an inline patchesStrategicMerge", "patchesStrategicMerge:\n- |\n  apiVersion: v1\n  kind: ConfigMap\n", good, nil, "an inline patchesStrategicMerge entry is not supported", true},
		{"a patch that is a string", "patches:\n- https://example.com/p.yaml\n", good, nil, "an entry is not a mapping", true},
		{"ssa Ignore as a label", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\n  labels:\n    kustomize.toolkit.fluxcd.io/ssa: Ignore\nspec:\n  ref:\n    commit: " + sha1 + "\n", nil, "kustomize.toolkit.fluxcd.io/ssa: Ignore (in labels)", false},
		{"ssa Ignore as a label, Merge as an annotation", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n  labels:\n    kustomize.toolkit.fluxcd.io/ssa: Ignore\n  annotations:\n    kustomize.toolkit.fluxcd.io/ssa: Merge\n", nil, "ssa: Ignore (in labels)", false},
		{"a SOPS value in a label", "", "apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\n  labels:\n    kustomize.toolkit.fluxcd.io/reconcile: ENC[AES256_GCM,data:x]\nsops:\n  mac: x\n", nil, "in its labels or annotations", false},
		{"a variable in a label key", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n  labels:\n    \"${X:=kustomize.toolkit.fluxcd.io/reconcile}\": disabled\n", nil, "in its labels or annotations", false},
		{"the same key twice", "resources:\n- web.yaml\nresources:\n- https://example.com/x.yaml\n", good, map[string]string{"clusters/example/web.yaml": good}, "is there twice", true},
		{"prune disabled", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n  annotations:\n    kustomize.toolkit.fluxcd.io/prune: disabled\n", nil, "prune: disabled (in annotations)", false},
		{"an ArtifactGenerator", "", "apiVersion: source.extensions.fluxcd.io/v1beta1\nkind: ArtifactGenerator\nmetadata:\n  name: a\n", nil, "is not one this recipe knows", false},
		{"a remote component", "components:\n- https://example.com/c\n", good, nil, "is a URL", true},
		{"a remote base in bases", "bases:\n- github.com/example/base\n", good, nil, "is a URL", true},
		{"an absolute component", "components:\n- /etc/c\n", good, nil, "is an absolute path", true},
		{"an absolute base in bases", "bases:\n- /etc/b\n", good, nil, "is an absolute path", true},
		{"helmCharts with an absolute path", "helmCharts:\n- name: app\n  repo: /srv/charts\n", good, nil, "helmcharts is not allowed", true},
		{"a List with items", "", "apiVersion: v1\nkind: List\nitems:\n- apiVersion: source.toolkit.fluxcd.io/v1\n  kind: GitRepository\n  metadata:\n    name: example-app\n    namespace: flux-system\n", nil, "with items", false},
		{"items in another kind", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\nitems:\n- kind: GitRepository\n", nil, "with items", false},
		{"a variable that does not close", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n  namespace: example\n  finalizers:\n  - ${X:=a\ndata:\n  k: \"}\"\n", nil, "is not one closed", false},
		{"a variable in a variable", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\ndata:\n  k: ${A:=${B}}\n", nil, "is not one closed", false},
		{"an unknown kind of a Flux group", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: FutureSource\nmetadata:\n  name: f\n", nil, "the kind FutureSource", false},
		{"a suspended source", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\nspec:\n  suspend: true\n  ref:\n    commit: " + sha1 + "\n", nil, "is suspended", false},
		{"a Kustomization on a suspended source", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\nspec:\n  suspend: true\n  ref:\n    commit: " + sha1 + "\n---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: k2\nspec:\n  sourceRef:\n    kind: GitRepository\n    name: other\n", nil, "its spec.sourceRef GitRepository other is not in the repo", false},
		{"an encrypted secretGenerator file", "secretGenerator:\n- name: s\n  envs:\n  - s.env\n", good, map[string]string{"clusters/example/s.env": "KEY=ENC[AES256_GCM,data:x]\n"}, "is SOPS encrypted", true},
		{"an encrypted secretGenerator literal", "secretGenerator:\n- name: s\n  literals:\n  - KEY=ENC[AES256_GCM,data:x]\n", good, nil, "a literal is SOPS encrypted", true},
		{"a variable in a key", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\n${X}:\n- kind: GitRepository\n", nil, "at ${X}", false},
		{"a generator that reads the kustomization", "configMapGenerator:\n- name: c\n  files:\n  - kustomization.yaml\n", good, nil, "is a kustomization file", true},
		{"a merge key", "", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: ok\n  <<: {name: example-app}\n", nil, "a YAML merge key", false},
		{"a source suspended with y", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\nspec:\n  suspend: \"y\"\n  ref:\n    commit: " + sha1 + "\n", nil, "may be (spec.suspend is not false)", false},
		{"an open variable in a Secret", "", "apiVersion: v1\nkind: Secret\nmetadata:\n  name: s\nstringData:\n  password: p${ss-secret-part\n", nil, "at stringData.password", false},
		{"a HelmChart with no version", "", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: HelmChart\nmetadata:\n  name: c\nspec:\n  chart: app\n", nil, "has no exact chart version", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFluxHost(t, "")
			tree := f.fluxTree(c.kust, c.built, c.more)
			out, code := f.run("check", map[string]string{"PULLGATE_TREE": tree})
			if code != 1 || !strings.Contains(out, c.want) {
				t.Fatalf("exit %d, want 1 and %q:\n%s", code, c.want, out)
			}
			if strings.Contains(out, "secret-part") || strings.Contains(out, "Traceback") {
				t.Fatalf("a value of the repo, or a traceback, in the output:\n%s", out)
			}
			log := f.dockerLog()
			if c.noBuild && strings.Contains(log, "kustomize") {
				t.Fatalf("kustomize ran before the rules refused the files:\n%s", log)
			}
			if strings.Contains(log, "kubectl") || strings.Contains(log, "flux ") {
				t.Fatalf("check must not reach the cluster:\n%s", log)
			}
		})
	}
}

func TestFluxCheckPasses(t *testing.T) {
	t.Parallel()
	f := newFluxHost(t, "")
	built := deploy("web", "example/app@sha256:"+d1) + "---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: other\nspec:\n  ref:\n    commit: " + sha1 + "\n---\napiVersion: source.toolkit.fluxcd.io/v1beta2\nkind: OCIRepository\nmetadata:\n  name: charts\nspec:\n  ref:\n    digest: sha256:" + d2 + "\n---\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h\nspec:\n  chartRef:\n    kind: OCIRepository\n    name: charts\n---\napiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata:\n  name: h2\nspec:\n  chart:\n    spec:\n      version: 1.2.3\n      sourceRef:\n        kind: HelmRepository\n        name: anywhere\n  values:\n    since: 2026-01-01\n---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: k2\nspec:\n  path: ./x\n  sourceRef:\n    kind: GitRepository\n    name: other\n"
	tree := f.fluxTree("Resources:\n- ../../base\n- web.yaml\ngenerators:\n- gen.yaml\ntransformers:\n- |\n  apiVersion: builtin\n  kind: PatchTransformer\n  metadata:\n    name: p\n  path: web.yaml\n", built, map[string]string{
		"base/kustomization.yaml":      kz + "resources:\n- ns.yaml\n",
		"base/ns.yaml":                 "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: example\n",
		"clusters/example/web.yaml":    "x: 1\n",
		"clusters/example/gen.yaml":    "apiVersion: builtin\nkind: ConfigMapGenerator\nmetadata:\n  name: c\n",
		"clusters/example/unused.yaml": "not: [valid",
	})
	write(t, filepath.Join(tree, "clusters/example/.build.yaml"), built+"---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: vars\ndata:\n  a: ${A}\n  b: x-${B:=default}-y\n", 0o644)
	out, code := f.run("check", map[string]string{"PULLGATE_TREE": tree})
	if code != 0 || !strings.Contains(out, "passes the checks") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	log := f.dockerLog()
	if !strings.Contains(log, "kustomize build --load-restrictor LoadRestrictionsRootOnly -- "+tree+"/clusters/example") {
		t.Fatalf("build flags:\n%s", log)
	}
	for _, bad := range []string{"--enable-helm", "--enable-alpha-plugins", "--enable-exec", "--enable-star", "--network", "kubectl", "flux "} {
		if strings.Contains(log, bad) {
			t.Fatalf("%s in:\n%s", bad, log)
		}
	}

	// kustomize = "": kubectl kustomize, with the same flags and no cluster.
	g := newFluxHost(t, "kustomize = \"\"\n")
	write(t, filepath.Join(g.base, "bin", "kubectl"), "#!/bin/sh\nprintf 'kubectl %s\\n' \"$*\" >>\"$FAKE_LOG\"\nfor a; do d=$a; done\ncat \"$d/.build.yaml\"\n", 0o755)
	tree = g.fluxTree("", deploy("web", "x"), nil)
	if out, code := g.run("check", map[string]string{"PULLGATE_TREE": tree}); code != 0 {
		t.Fatalf("kubectl kustomize: exit %d:\n%s", code, out)
	}
	if log := g.dockerLog(); !strings.HasPrefix(log, "kubectl kustomize --load-restrictor LoadRestrictionsRootOnly -- ") || strings.Contains(log, "--kubeconfig") {
		t.Fatalf("kubectl kustomize:\n%s", log)
	}
}

func TestFluxCheckNothingToApply(t *testing.T) {
	t.Parallel()
	f := newFluxHost(t, "")
	old := f.fluxTree("", deploy("web", "a")+"---\n"+deploy("db", "b"), nil)
	same := f.fluxTree("# a comment\n", deploy("db", "b")+"---\n"+deploy("web", "a"), map[string]string{"README.md": "changed"})
	if out, code := f.run("check", map[string]string{"PULLGATE_TREE": same, "PULLGATE_OLD_TREE": old}); code != 3 {
		t.Fatalf("the same objects: exit %d:\n%s", code, out)
	}
	// A number and a string that PyYAML reads the same are not the same.
	num := f.fluxTree("", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\nspec:\n  v: 1e-05\n", nil)
	str := f.fluxTree("", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: c\nspec:\n  v: \"1e-05\"\n", nil)
	if out, code := f.run("check", map[string]string{"PULLGATE_TREE": str, "PULLGATE_OLD_TREE": num}); code != 0 {
		t.Fatalf("a number that became a string: exit %d:\n%s", code, out)
	}
	if out, code := f.run("summary", map[string]string{"PULLGATE_TREE": str, "PULLGATE_OLD_TREE": num}); code != 0 || !strings.Contains(out, "Changed (1):") {
		t.Fatalf("a number that became a string, summary: exit %d:\n%s", code, out)
	}
	// After a failed apply, Flux may still be pinned to the failed commit:
	// the same objects must still be asked.
	if out, code := f.run("check", map[string]string{"PULLGATE_TREE": same, "PULLGATE_OLD_TREE": old, "PULLGATE_FAILED_SHA": sha2}); code != 0 {
		t.Fatalf("the same objects after a failure: exit %d:\n%s", code, out)
	}
	other := f.fluxTree("", deploy("web", "c"), nil)
	if out, code := f.run("check", map[string]string{"PULLGATE_TREE": other, "PULLGATE_OLD_TREE": old}); code != 0 {
		t.Fatalf("other objects: exit %d:\n%s", code, out)
	}
	// An old tree with a remote base is never built: no exit 3.
	bad := f.fluxTree("resources:\n- https://example.com/x\n", deploy("web", "c"), nil)
	f.resetLogs()
	if out, code := f.run("check", map[string]string{"PULLGATE_TREE": other, "PULLGATE_OLD_TREE": bad}); code != 0 || strings.Count(f.dockerLog(), "kustomize") != 1 {
		t.Fatalf("a bad old tree: exit %d:\n%s\n%s", code, out, f.dockerLog())
	}
}

func TestFluxSummary(t *testing.T) {
	t.Parallel()
	f := newFluxHost(t, "")
	secret := func(v string) string {
		return "apiVersion: v1\nkind: Secret\nmetadata:\n  name: token\n  namespace: example\ndata:\n  key: " + v + "\n"
	}
	old := f.fluxTree("", deploy("web", "a")+"---\n"+deploy("gone", "a")+"---\n"+secret("b2xk")+"---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: legacy\n"+
		"---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: gone-src\n  namespace: flux-system\n", nil)
	newBuilt := deploy("web", "b") + "---\n" + deploy("new", "a") + "---\n" + secret("c2VjcmV0LXZhbHVl") +
		"---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: admin2\n" +
		"---\napiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRoleBinding\nmetadata:\n  name: admin2\n" +
		"---\napiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: x.example.com\n" +
		"---\napiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata:\n  name: other\n  namespace: flux-system\nspec:\n  path: ./x\n  sourceRef:\n    kind: GitRepository\n    name: side\n" +
		"---\napiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: side\n  namespace: flux-system\nspec:\n  url: ssh://git.example.com/config-repo\n  ref:\n    commit: " + sha1 + "\n" +
		"---\napiVersion: example.com/v1\nkind: Deployment\nmetadata:\n  name: web\n  namespace: example\n" +
		"---\napiVersion: v1\nkind: Pod\nmetadata:\n  name: p\n  namespace: example\nspec:\n  hostNetwork: true\n  volumes:\n  - name: h\n    hostPath:\n      path: /\n  containers:\n  - name: c\n    securityContext:\n      privileged: true\n"
	tree := f.fluxTree("", newBuilt, nil)
	out, code := f.run("summary", map[string]string{"PULLGATE_TREE": tree, "PULLGATE_OLD_TREE": old})
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	for _, w := range []string{
		"WARN: ClusterRole admin2 (new)", "WARN: ClusterRoleBinding admin2 (new)", "WARN: CustomResourceDefinition x.example.com (new)",
		"WARN: Namespace legacy is removed", "WARN: Secret example/token changed (its values are not shown)",
		"WARN: Flux objects (new): url git.example.com/config-repo of GitRepository flux-system/side, path ./x of Kustomization flux-system/other", "WARN: Pod example/p uses hostNetwork: true",
		"WARN: Pod example/p uses hostPath", "WARN: Pod example/p uses privileged: true",
		"WARN: GitRepository flux-system/gone-src is a Flux object (removed)",
		"New (8):", "Deployment example/new", "Removed (3):", "Deployment example/gone", "Changed (2):", "Deployment example/web",
		"postBuild, SOPS",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("no %q", w)
		}
	}
	if strings.Contains(out, "c2VjcmV0") || strings.Contains(out, "b2xk") {
		t.Error("the summary shows a value of a Secret")
	}
	if i, j := strings.Index(out, "WARN: "), strings.Index(out, "New ("); i < 0 || j < i || strings.LastIndex(out, "WARN: ") > j {
		t.Errorf("the WARN: lines must come first:\n%s", out)
	}
	if t.Failed() {
		t.Log(out)
	}
	// With at most 10 warnings, each Flux object shows all of where it points.
	few := f.fluxTree("", newBuilt[strings.Index(newBuilt, "---\napiVersion: kustomize.toolkit"):], nil)
	out2, code := f.run("summary", map[string]string{"PULLGATE_TREE": few, "PULLGATE_OLD_TREE": few + "-none"})
	for _, w := range []string{
		"WARN: Kustomization flux-system/other is a Flux object (new): path ./x, source GitRepository side",
		"WARN: GitRepository flux-system/side is a Flux object (new): url ssh://git.example.com/config-repo, commit " + sha1,
	} {
		if code != 0 || !strings.Contains(out2, w) {
			t.Errorf("code %d, no %q in:\n%s", code, w, out2)
		}
	}
	// The first apply: no old tree, all new.
	if out, code := f.run("summary", map[string]string{"PULLGATE_TREE": tree}); code != 0 || !strings.Contains(out, "New (10):") {
		t.Fatalf("first apply: exit %d:\n%s", code, out)
	}
}

// gatedKs is a gated Kustomization as kubectl get prints it.
func gatedKs(name, path, source, target string) string {
	return `{"kind":"Kustomization","metadata":{"name":"` + name + `","namespace":"flux-system"},"spec":{"path":"` + path + `","targetNamespace":"` + target + `","sourceRef":{"kind":"GitRepository","name":"` + source + `"}}}`
}

func (f *fhost) gated() {
	write(f.t, filepath.Join(f.k8s, "gitrepository-example-app.json"), `{"metadata":{"name":"example-app"},"spec":{"url":"ssh://git@git.example.com/owner/config-repo.git","ref":{"branch":"main","commit":"`+sha1+`"}}}`, 0o644)
	for _, k := range []string{"infra", "apps"} {
		write(f.t, filepath.Join(f.k8s, "kustomization-"+k+".json"), gatedKs(k, "./clusters/example", "example-app", ""), 0o644)
	}
	f.kustomizations(gatedKs("infra", "./clusters/example", "example-app", ""), gatedKs("apps", "./clusters/example", "example-app", ""), gatedKs("other", "./x", "other-source", ""))
	f.helmcharts(`{"kind":"HelmChart","metadata":{"name":"c","namespace":"flux-system"},"spec":{"sourceRef":{"kind":"HelmRepository","name":"example-app"}}}`)
}

// helmcharts is what "kubectl get helmcharts -o json" prints.
func (f *fhost) helmcharts(items ...string) {
	write(f.t, filepath.Join(f.k8s, "helmcharts.json"), `{"items":[`+strings.Join(items, ",")+`]}`, 0o644)
}

// kustomizations is what "kubectl get kustomizations -o json" prints.
func (f *fhost) kustomizations(items ...string) {
	write(f.t, filepath.Join(f.k8s, "kustomizations.json"), `{"items":[`+strings.Join(items, ",")+`]}`, 0o644)
}

func TestFluxApplyGated(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ body, want string }{
		"another source":               {gatedKs("apps", "./clusters/example", "other", ""), "does not use the GitRepository"},
		"another path":                 {gatedKs("apps", "./clusters/other", "example-app", ""), "builds ./clusters/other"},
		"the gated namespace":          {gatedKs("apps", "clusters/example", "example-app", "flux-system"), "has spec.targetNamespace"},
		"a Kustomization not found":    {"", "cannot be read"},
		"components":                   {`{"metadata":{"name":"apps"},"spec":{"path":"clusters/example","components":["../c"],"sourceRef":{"kind":"GitRepository","name":"example-app"}}}`, "has spec.components"},
		"a source with ignore":         {"ignore", "has spec.ignore"},
		"a source on a branch":         {"branch", "has no full spec.ref.commit"},
		"live commonMetadata":          {`{"metadata":{"name":"apps"},"spec":{"path":"clusters/example","commonMetadata":{"labels":{"a":"b"}},"sourceRef":{"kind":"GitRepository","name":"example-app"}}}`, "has spec.commonMetadata"},
		"live images":                  {`{"metadata":{"name":"apps"},"spec":{"path":"clusters/example","images":[{"name":"a"}],"sourceRef":{"kind":"GitRepository","name":"example-app"}}}`, "has spec.images"},
		"a live ignore":                {`{"metadata":{"name":"apps"},"spec":{"path":"clusters/example","ignore":"*.yaml","sourceRef":{"kind":"GitRepository","name":"example-app"}}}`, "has spec.ignore"},
		"a live overlay":               {`{"metadata":{"name":"apps"},"spec":{"path":"clusters/example","patches":[{"patch":"x"}],"sourceRef":{"kind":"GitRepository","name":"example-app"}}}`, "has spec.patches"},
		"a name prefix":                {`{"metadata":{"name":"apps"},"spec":{"path":"clusters/example","namePrefix":"prod-","sourceRef":{"kind":"GitRepository","name":"example-app"}}}`, "has spec.namePrefix"},
		"postBuild from the repo":      {`{"metadata":{"name":"apps"},"spec":{"path":"clusters/example","postBuild":{"substituteFrom":[{"kind":"ConfigMap","name":"vars"}]},"sourceRef":{"kind":"GitRepository","name":"example-app"}}}`, "takes postBuild variables from ConfigMap vars"},
		"a source with include":        {"include", "has spec.include"},
		"a source with sparseCheckout": {"sparseCheckout", "has spec.sparseCheckout"},
		"a suspended source":           {"suspend", "has spec.suspend"},
		"a suspended Kustomization":    {`{"metadata":{"name":"apps"},"spec":{"path":"clusters/example","suspend":true,"sourceRef":{"kind":"GitRepository","name":"example-app"}}}`, "is suspended"},
		"a GitRepository of the build on this repo, percent escaped": {"samerepo%", "on this same repo"},
		"another Kustomization on the gated source":                  {"others", "the Kustomization flux-system/sneaky reads the gated GitRepository"},
		"no list of Kustomizations":                                  {"nolist", "cannot be listed"},
		"a gated name in another namespace":                          {"samename", "the Kustomization team/apps reads the gated GitRepository"},
		"a HelmChart on the gated source":                            {"chart", "the HelmChart flux-system/app reads the gated GitRepository"},
		"a GitRepository of the build on this repo":                  {"samerepo", "on this same repo"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFluxHost(t, "")
			f.gated()
			tree := f.fluxTree("", deploy("web", "a")+"---\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: vars\n", nil)
			p := filepath.Join(f.k8s, "kustomization-apps.json")
			switch c.body {
			case "branch":
				write(t, filepath.Join(f.k8s, "gitrepository-example-app.json"), `{"metadata":{"name":"example-app"},"spec":{"ref":{"branch":"main"}}}`, 0o644)
			case "ignore", "include", "sparseCheckout":
				write(t, filepath.Join(f.k8s, "gitrepository-example-app.json"), `{"metadata":{"name":"example-app"},"spec":{"ref":{"commit":"`+sha1+`"},"`+c.body+`":[{"x":1}]}}`, 0o644)
			case "others":
				f.kustomizations(gatedKs("apps", "./clusters/example", "example-app", ""), `{"kind":"Kustomization","metadata":{"name":"sneaky","namespace":"flux-system"},"spec":{"path":"./other","sourceRef":{"kind":"GitRepository","name":"example-app"}}}`)
			case "samename":
				f.kustomizations(gatedKs("apps", "./clusters/example", "example-app", ""), `{"kind":"Kustomization","metadata":{"name":"apps","namespace":"team"},"spec":{"path":"./other","sourceRef":{"kind":"GitRepository","name":"example-app","namespace":"flux-system"}}}`)
			case "chart":
				f.helmcharts(`{"kind":"HelmChart","metadata":{"name":"app","namespace":"flux-system"},"spec":{"chart":"./charts/app","sourceRef":{"kind":"GitRepository","name":"example-app"}}}`)
			case "nolist":
				if err := os.Remove(filepath.Join(f.k8s, "kustomizations.json")); err != nil {
					t.Fatal(err)
				}
			case "samerepo":
				tree = f.fluxTree("", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: side\n  namespace: flux-system\nspec:\n  url: https://GIT.example.com/owner/config-repo/\n  ref:\n    commit: "+sha1+"\n", nil)
			case "samerepo%":
				tree = f.fluxTree("", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: side\n  namespace: flux-system\nspec:\n  url: https://git.example.com/owner/config%2Drepo.git\n  ref:\n    commit: "+sha1+"\n", nil)
			case "suspend":
				write(t, filepath.Join(f.k8s, "gitrepository-example-app.json"), `{"metadata":{"name":"example-app"},"spec":{"ref":{"commit":"`+sha1+`"},"suspend":true}}`, 0o644)
			case "":
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
			default:
				write(t, p, c.body, 0o644)
			}
			out, code := f.run("apply", map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SHA": sha2})
			if code == 0 || !strings.Contains(out, c.want) || !strings.Contains(out, "Nothing was changed") || strings.Contains(f.dockerLog(), "patch") || strings.Contains(f.dockerLog(), "flux ") {
				t.Fatalf("exit %d, want %q:\n%s\n%s", code, c.want, out, f.dockerLog())
			}
		})
	}
}

func TestFluxApply(t *testing.T) {
	t.Parallel()
	f := newFluxHost(t, "")
	f.gated()
	report := filepath.Join(f.base, "report")
	write(t, report, "", 0o600)
	tree := f.fluxTree("", deploy("web", "a"), nil)
	out, code := f.run("apply", map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SHA": sha2, "PULLGATE_REPORT_FILE": report})
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	var calls []string
	for _, l := range strings.Split(strings.TrimSpace(f.dockerLog()), "\n") {
		if !strings.HasPrefix(l, "kustomize ") {
			calls = append(calls, l)
		}
	}
	k := "--kubeconfig " + f.conf + " --namespace flux-system "
	want := []string{
		"kubectl " + k + "get gitrepository example-app -o json",
		"kubectl " + k + "get kustomizations --all-namespaces -o json",
		"kubectl " + k + "get helmcharts --all-namespaces -o json",
		"kubectl " + k + "get kustomization infra -o json",
		"kubectl " + k + "get kustomization apps -o json",
		"kubectl " + k + `patch gitrepository example-app --type merge -p {"spec":{"ref":{"commit":"` + sha2 + `"}}}`,
		"flux " + k + "reconcile source git example-app --timeout 2s",
		"flux " + k + "reconcile kustomization infra --timeout 2s",
		"flux " + k + "reconcile kustomization apps --timeout 2s",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
	if !strings.HasPrefix(f.dockerLog(), "kustomize build") {
		t.Fatal("apply must build and check the tree again before the patch")
	}
	b, _ := os.ReadFile(report)
	if !strings.Contains(string(b), "pinned to "+sha2) || !strings.Contains(string(b), "reconciled the Kustomizations infra apps") {
		t.Fatalf("report:\n%s", b)
	}

	// The rules again, as root: a tree that check would refuse changes nothing.
	for name, tr := range map[string]string{
		"a remote base":  f.fluxTree("resources:\n- https://example.com/x\n", deploy("web", "a"), nil),
		"a gated object": f.fluxTree("", "apiVersion: source.toolkit.fluxcd.io/v1\nkind: GitRepository\nmetadata:\n  name: example-app\n  namespace: flux-system\n", nil),
	} {
		f.resetLogs()
		out, code := f.run("apply", map[string]string{"PULLGATE_TREE": tr, "PULLGATE_SHA": sha2})
		if code == 0 || !strings.Contains(out, "Nothing was changed") || strings.Contains(f.dockerLog(), "kubectl") {
			t.Fatalf("%s: exit %d:\n%s\n%s", name, code, out, f.dockerLog())
		}
	}
	// [repo] dir in the instance config, or no instance config: the rules
	// would read another folder than Flux builds.
	for name, body := range map[string]string{
		"[repo] dir":         "[repo]\nurl = \"x\"\ndir = \"deploy\"\n",
		"no instance config": "",
		"not TOML":           "[repo\n",
	} {
		if body == "" {
			if err := os.Remove(f.instance); err != nil {
				t.Fatal(err)
			}
		} else {
			write(t, f.instance, body, 0o600)
		}
		f.resetLogs()
		out, code := f.run("apply", map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SHA": sha2})
		if code == 0 || !strings.Contains(out, "Nothing was changed") || strings.Contains(f.dockerLog(), "kubectl") {
			t.Fatalf("%s: exit %d:\n%s\n%s", name, code, out, f.dockerLog())
		}
	}
	write(t, f.instance, "[repo]\nurl = \"x\"\n", 0o600)
	// A short SHA, a kubeconfig that others can read, a failed patch.
	f.resetLogs()
	if _, code := f.run("apply", map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SHA": sha2[:12]}); code == 0 || strings.Contains(f.dockerLog(), "kubectl") {
		t.Fatal("a short SHA was applied")
	}
	if out, code := f.run("apply", map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SHA": sha2, "FAKE_PATCH_FAIL": "1"}); code == 0 || strings.Contains(f.dockerLog(), "flux ") || !strings.Contains(out, "may or may not be set") {
		t.Fatalf("a failed patch: exit %d:\n%s", code, out)
	}
	if err := os.Chmod(f.conf, 0o644); err != nil {
		t.Fatal(err)
	}
	f.resetLogs()
	if out, code := f.run("apply", map[string]string{"PULLGATE_TREE": tree, "PULLGATE_SHA": sha2}); code == 0 || !strings.Contains(out, "chmod 0600") || strings.Contains(f.dockerLog(), "kubectl") {
		t.Fatalf("a kubeconfig that others can read: exit %d:\n%s", code, out)
	}
}

func TestFluxRollback(t *testing.T) {
	t.Parallel()
	f := newFluxHost(t, "")
	f.gated()
	old := f.fluxTree("", deploy("web", "a"), nil)
	failed := f.fluxTree("", deploy("web", "b"), nil)
	// pullgate gives no report file in a rollback (DESIGN.md section 11).
	out, code := f.run("apply", map[string]string{"PULLGATE_TREE": old, "PULLGATE_OLD_TREE": failed, "PULLGATE_SHA": sha1, "PULLGATE_OLD_SHA": sha2, "PULLGATE_ROLLBACK": "1", "PULLGATE_REPORT_FILE": ""})
	if code != 0 || !strings.Contains(f.dockerLog(), `{"spec":{"ref":{"commit":"`+sha1+`"}}}`) || strings.Contains(f.dockerLog(), sha2) {
		t.Fatalf("exit %d:\n%s\n%s", code, out, f.dockerLog())
	}
	if _, err := os.Stat(filepath.Join(old, "report")); err == nil {
		t.Fatal("a report was written in the rollback")
	}
}

func gitrepo(rev string) string {
	return gitrepoReady(rev, "True")
}

func gitrepoReady(rev, ready string) string {
	return `{"metadata":{"name":"example-app","generation":2},"status":{"artifact":{"revision":"` + rev + `"},"conditions":[{"type":"Ready","status":"` + ready + `","reason":"R","message":"m"}]}}`
}

func ks(name string, gen, observed int, rev, ready, msg string) string {
	return `{"metadata":{"name":"` + name + `","generation":` + strconv.Itoa(gen) + `},"status":{"observedGeneration":` + strconv.Itoa(observed) +
		`,"lastAppliedRevision":"` + rev + `","conditions":[{"type":"Ready","status":"` + ready + `","reason":"R","message":"` + msg + `"}]}}`
}

func TestFluxHealth(t *testing.T) {
	at := "main@sha1:" + sha2
	cases := []struct {
		name  string
		files map[string]string
		ok    bool
		want  string
	}{
		{"Ready at the SHA", map[string]string{"gitrepository-example-app.json": gitrepo(at), "kustomization-infra.json": ks("infra", 3, 3, at, "True", ""), "kustomization-apps.json": ks("apps", 1, 1, "sha1:"+sha2, "True", "")}, true, "Ready at the commit"},
		{"Ready after a wait", map[string]string{"gitrepository-example-app.1.json": gitrepo("main@sha1:" + sha1), "gitrepository-example-app.json": gitrepo(at), "kustomization-infra.json": ks("infra", 3, 3, at, "True", ""), "kustomization-apps.1.json": ks("apps", 2, 1, at, "True", ""), "kustomization-apps.json": ks("apps", 2, 2, at, "True", "")}, true, "Ready at the commit"},
		{"Ready at another revision", map[string]string{"gitrepository-example-app.json": gitrepo(at), "kustomization-infra.json": ks("infra", 3, 3, at, "True", ""), "kustomization-apps.json": ks("apps", 1, 1, "main@sha1:"+sha1, "True", "")}, false, "Kustomization apps: the last applied revision is main@sha1:" + sha1},
		{"the source at another revision", map[string]string{"gitrepository-example-app.json": gitrepo("main@sha1:" + sha1), "kustomization-infra.json": ks("infra", 3, 3, at, "True", ""), "kustomization-apps.json": ks("apps", 1, 1, at, "True", "")}, false, "GitRepository example-app: the artifact is at main@sha1:" + sha1},
		{"not Ready", map[string]string{"gitrepository-example-app.json": gitrepo(at), "kustomization-infra.json": ks("infra", 3, 3, at, "False", "health check failed\\u001b[31m"), "kustomization-apps.json": ks("apps", 1, 1, at, "True", "")}, false, "Kustomization infra: not Ready: R: health check failed?[31m"},
		{"an old observedGeneration", map[string]string{"gitrepository-example-app.json": gitrepo(at), "kustomization-infra.json": ks("infra", 4, 3, at, "True", ""), "kustomization-apps.json": ks("apps", 1, 1, at, "True", "")}, false, "generation 4 is not observed yet"},
		{"a short SHA only", map[string]string{"gitrepository-example-app.json": gitrepo("main@sha1:" + sha2[:12]), "kustomization-infra.json": ks("infra", 3, 3, at, "True", ""), "kustomization-apps.json": ks("apps", 1, 1, at, "True", "")}, false, "not at the commit"},
		{"the source not Ready", map[string]string{"gitrepository-example-app.json": gitrepoReady(at, "False"), "kustomization-infra.json": ks("infra", 3, 3, at, "True", ""), "kustomization-apps.json": ks("apps", 1, 1, at, "True", "")}, false, "GitRepository example-app: not Ready"},
		{"a Kustomization that is missing", map[string]string{"gitrepository-example-app.json": gitrepo(at), "kustomization-infra.json": ks("infra", 3, 3, at, "True", "")}, false, "kubectl get failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The deadline counts whole seconds, so with 2 seconds the
			// second look may come too late on a slow runner. A case that
			// must pass after a wait gets more time; the failures keep 2.
			extra := ""
			if c.ok {
				extra = "health_timeout = 10\n"
			}
			f := newFluxHost(t, extra)
			for n, body := range c.files {
				write(t, filepath.Join(f.k8s, n), body, 0o644)
			}
			out, code := f.run("health", map[string]string{"PULLGATE_TREE": f.fluxTree("", "", nil), "PULLGATE_SHA": sha2})
			if (code == 0) != c.ok || !strings.Contains(out, c.want) {
				t.Fatalf("exit %d, want ok=%v and %q:\n%s", code, c.ok, c.want, out)
			}
			if !c.ok && !strings.Contains(out, "did not apply "+sha2+" in 2 seconds") {
				t.Fatalf("no timeout reason last:\n%s", out)
			}
		})
	}
}

func TestFluxSettings(t *testing.T) {
	t.Parallel()
	for name, extra := range map[string]string{
		"no source":           "source = \"\"\n",
		"a bad source":        "source = \"Example App\"\n",
		"no kustomizations":   "kustomizations = []\n",
		"a bad kustomization": "kustomizations = [\"a/b\"]\n",
		"a bad namespace":     "namespace = \"-x\"\n",
		"an absolute path":    "path = \"/etc\"\n",
		"a path with ..":      "path = \"../x\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFluxHost(t, extra)
			tree := f.fluxTree("", deploy("web", "a"), nil)
			if out, code := f.run("check", map[string]string{"PULLGATE_TREE": tree}); code != 1 || !strings.Contains(out, "Fix:") || strings.Contains(f.dockerLog(), "kustomize") {
				t.Fatalf("exit %d:\n%s", code, out)
			}
		})
	}
}
