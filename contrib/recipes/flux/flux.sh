# shellcheck shell=sh
# shellcheck disable=SC2034 # the scripts use these variables
# The shared code of the scripts of the flux recipe. Sourced after
# lib/common.sh and pg_init.

# fx_name VALUE KEY: a Kubernetes name (RFC 1123), or die.
fx_name() {
	case $1 in
	'' | *[!a-z0-9.-]* | [.-]* | *[.-]) pg_die "$2 in $PG_SETTINGS is \"$1\", not a Kubernetes name. Fix: set $2 to the name of the object, like \"example-app\"." ;;
	esac
}

# fx_load reads and checks the settings that every script needs.
fx_load() {
	NAME=${PULLGATE_INSTANCE:-}
	case $NAME in
	'' | *[!a-z0-9-]*) pg_die "PULLGATE_INSTANCE is empty or not an instance name. Fix: run this script from pullgate." ;;
	esac
	PY=$(pg_setting python3)
	pg_program "$PY" python3
	KUBECTL=$(pg_setting kubectl)
	KUSTOMIZE=$(pg_setting kustomize)
	NAMESPACE=$(pg_setting namespace)
	fx_name "$NAMESPACE" namespace
	SOURCE=$(pg_setting source)
	fx_name "$SOURCE" source
	KS=$(pg_setting_list kustomizations)
	[ -n "$KS" ] || pg_die "kustomizations in $PG_SETTINGS is empty. Fix: set kustomizations = [\"NAME\"], the Kustomization objects to wait for."
	for _k in $KS; do
		fx_name "$_k" kustomizations
	done
	KPATH=$(pg_setting path)
	case $KPATH in
	/* | *..*) pg_die "path in $PG_SETTINGS is \"$KPATH\". Fix: set path to a folder of the repo, relative to its top, like \"clusters/example\"." ;;
	esac
	# A private home for the tools: no login, no cache, no plugin of
	# another user.
	FX_TMP=$(mktemp -d)
	trap 'rm -rf "$FX_TMP"' EXIT
	HOME=$FX_TMP
	XDG_CONFIG_HOME=$FX_TMP/config
	KUSTOMIZE_PLUGIN_HOME=$FX_TMP/no-plugins
	export HOME XDG_CONFIG_HOME KUSTOMIZE_PLUGIN_HOME
}

# fx_py CMD ARGS...: flux.py.
fx_py() {
	"$PY" -I -B "$RECIPE_DIR/flux.py" "$@"
}

# fx_ks_args: the --kustomization NS/NAME arguments for flux.py.
fx_ks_args() {
	for _k in $KS; do
		printf -- '--kustomization\n%s/%s\n' "$NAMESPACE" "$_k"
	done
}

# fx_rules TREE: the rules of the raw files, before kustomize reads them.
fx_rules() {
	fx_py rules --tree "$1" --path "$KPATH"
}

# fx_build TREE OUT: kustomize build of path, with no Helm, no plugins and
# no exec functions, and only files of the kustomization root.
fx_build() {
	if [ -n "$KUSTOMIZE" ]; then
		pg_program "$KUSTOMIZE" kustomize
		"$KUSTOMIZE" build --load-restrictor LoadRestrictionsRootOnly -- "$1/$KPATH" >"$2"
	else
		pg_program "$KUBECTL" kubectl
		"$KUBECTL" kustomize --load-restrictor LoadRestrictionsRootOnly -- "$1/$KPATH" >"$2"
	fi
}

# fx_objects BUILT: the rules of the built objects.
fx_objects() {
	set -f
	# shellcheck disable=SC2046
	fx_py objects --built "$1" --source "$NAMESPACE/$SOURCE" $(fx_ks_args)
	_rc=$?
	set +f
	return $_rc
}

# fx_all TREE OUT: every rule of check on TREE, the build in OUT.
fx_all() {
	fx_rules "$1" || return 1
	fx_build "$1" "$2" || { echo "flux: kustomize build failed (above)." >&2; return 1; }
	fx_objects "$2" || return 1
}

# fx_instance: the instance config of pullgate has no [repo] dir, else the
# rules read another folder than Flux builds (root only).
fx_instance() {
	_ic=$(pg_setting instance_config)
	[ -n "$_ic" ] || _ic=/etc/pullgate/$NAME.toml
	FX_INSTANCE=$_ic
	fx_py instance --file "$_ic" || pg_die "apply: the instance config $_ic is not as this recipe needs (above). Nothing was changed."
}

# fx_cluster: the kubeconfig, for apply and health (root only).
fx_cluster() {
	pg_program "$KUBECTL" kubectl
	KCONF=$(pg_setting kubeconfig)
	[ -n "$KCONF" ] || pg_die "kubeconfig in $PG_SETTINGS is empty. Fix: set kubeconfig to the kubeconfig of the recipe's service account, a file of root with mode 0600 (README.md, \"The Role\")."
	pg_secret_file "$KCONF"
}

# fx_kubectl ARGS...: kubectl in the namespace, with the kubeconfig.
fx_kubectl() {
	"$KUBECTL" --kubeconfig "$KCONF" --namespace "$NAMESPACE" "$@"
}

# fx_gated: the gated GitRepository has no ignore or include, and each
# gated Kustomization in the cluster builds the path of the
# settings from the gated source (root only, after fx_cluster). $1: the
# build output, if there is one.
fx_gated() {
	fx_kubectl get gitrepository "$SOURCE" -o json >"$FX_TMP/gated.json" || {
		echo "flux: the GitRepository $NAMESPACE/$SOURCE cannot be read with $KCONF (above). Fix: make it by hand (README.md of the recipe, \"Setup\") and check the Role." >&2
		return 1
	}
	fx_py source --file "$FX_TMP/gated.json" --built "${1:-}" --instance "${FX_INSTANCE:-}" || return 1
	if ! fx_kubectl get kustomizations --all-namespaces -o json >"$FX_TMP/all.json" ||
		! fx_kubectl get helmcharts --all-namespaces -o json >"$FX_TMP/charts.json"; then
		echo "flux: the Kustomizations and HelmCharts of the cluster cannot be listed with $KCONF (above). Fix: give the service account list on kustomizations and helmcharts in all namespaces (README.md of the recipe, \"The Role\")." >&2
		return 1
	fi
	set -f
	# shellcheck disable=SC2046
	fx_py others --file "$FX_TMP/all.json" --file "$FX_TMP/charts.json" --source "$NAMESPACE/$SOURCE" $(fx_ks_args) || {
		set +f
		return 1
	}
	set +f
	for _k in $KS; do
		fx_kubectl get kustomization "$_k" -o json >"$FX_TMP/gated.json" || {
			echo "flux: the Kustomization $NAMESPACE/$_k cannot be read with $KCONF (above). Fix: make it by hand (README.md of the recipe, \"Setup\") and check the Role." >&2
			return 1
		}
		fx_py gated --file "$FX_TMP/gated.json" --source "$NAMESPACE/$SOURCE" --path "$KPATH" --built "${1:-}" || return 1
	done
}
