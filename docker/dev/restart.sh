#!/bin/bash
# Enterprise plugins built from the signer repo source by every make below, when the signer
# credentials (PLUGIN_SIGNER_USER + PLUGIN_SIGNER_TOKEN) are in the environment (#2475);
# PLUGIN_ENTERPRISE=OFF in the environment builds the public plugins only.
export PLUGIN_ENTERPRISE="${PLUGIN_ENTERPRISE:-ON}"
arg="${1:-pro}"

# The Go release go.mod requires: the image may carry an older Go with GOTOOLCHAIN=local,
# which refuses the build (go.mod requires go >= ...). auto fetches the toolchain go.mod names.
if [ -z "$GOTOOLCHAIN" ] || [ "$GOTOOLCHAIN" = "local" ]; then
    export GOTOOLCHAIN=auto
fi

# A failed build never restarts: the running process stays as it is, the error says why.
build() {
    if ! make "$@"; then
        echo "restart.sh: the build failed (make $*): nothing restarted, the running replication-manager is unchanged" >&2
        exit 1
    fi
}

# Build first while the old process is still running
case "$arg" in
    run|RUN|run-osc|RUN-OSC)
        # No build needed
        ;;
    skip|SKIP)
        build cli pro WITH_REACT=OFF
        ;;
    v2|V2)
        build cli pro osc WITH_REACT=OFF
        ;;
    osc|OSC)
        build cli osc
        ;;
    *)
        build cli pro
        ;;
esac

# Stop the running process
./stop.sh

# Start with "run" flag to skip rebuild
case "$arg" in
    osc|OSC|run-osc|RUN-OSC|v2|V2)
        ./run.sh run-osc
        ;;
    *)
        ./run.sh run
        ;;
esac
