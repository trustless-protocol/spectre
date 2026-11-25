#!/bin/sh

set -eu

fail() {
	printf 'attestor-entrypoint: %s\n' "$*" >&2
	exit 1
}

if [ "${1:-}" != "start" ]; then
	exec /usr/local/bin/attestor "$@"
fi

config_path="${ATTESTOR_CONFIG:-/config/config.json}"
grpc_listen_address="${ATTESTOR_GRPC_LISTEN_ADDRESS:-0.0.0.0:50051}"
# The daemon refuses a gRPC address other than loopback unless told otherwise.
# Inside the container it binds every interface so that the Docker publish rule
# decides who reaches it.
grpc_allow_non_loopback="${ATTESTOR_GRPC_ALLOW_NON_LOOPBACK:-true}"
metrics_listen_address="${ATTESTOR_METRICS_LISTEN_ADDRESS:-0.0.0.0:9090}"
attestor_state_path="${ATTESTOR_STATE_PATH:-/var/lib/spectre/attestor/attested-roots.json}"
rendered_config="/run/spectre/attestor.json"

[ -r "$config_path" ] || fail "config file is not readable: $config_path"
case "$grpc_allow_non_loopback" in
true | false) ;;
*) fail "ATTESTOR_GRPC_ALLOW_NON_LOOPBACK must be true or false: $grpc_allow_non_loopback" ;;
esac
mkdir -p "$(dirname "$attestor_state_path")" "$(dirname "$rendered_config")"

jq \
	--arg grpc_listen_address "$grpc_listen_address" \
	--argjson grpc_allow_non_loopback "$grpc_allow_non_loopback" \
	--arg metrics_listen_address "$metrics_listen_address" \
	--arg attestor_state_path "$attestor_state_path" \
	'
	.grpc_listen_address = $grpc_listen_address
	| .grpc_allow_non_loopback = $grpc_allow_non_loopback
	| .metrics_listen_address = $metrics_listen_address
	| .attestor_state_path = $attestor_state_path
	' \
	"$config_path" >"$rendered_config"

chmod 600 "$rendered_config"

exec /usr/local/bin/attestor "$@" --config "$rendered_config"
