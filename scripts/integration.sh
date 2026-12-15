#!/bin/sh
# Run the client contract against a disposable S3-compatible server, the
# S3 gateway of SeaweedFS, which verifies Signature Version 4 on its own.
# Set SILO_ENDPOINT and the other SILO_* variables to test another service
# instead, such as MinIO, R2 or S3; see integration_test.go.
set -eu
cd "$(dirname "$0")/.."
server=
config=
cleanup() {
    if [ -n "$server" ]; then docker rm -fv "$server" >/dev/null; fi
    if [ -n "$config" ]; then rm -r "$config"; fi
}
trap cleanup EXIT
if [ -z "${SILO_ENDPOINT:-}" ]; then
    config=$(mktemp -d)
    cat > "$config/s3.json" <<'JSON'
{"identities": [{"name": "silo", "credentials": [{"accessKey": "silo-test", "secretKey": "silo-test-secret"}], "actions": ["Admin", "Read", "Write", "List", "Tagging"]}]}
JSON
    server=$(docker run -d --rm -v "$config:/etc/silo:ro" -p 127.0.0.1::8333 \
        chrislusf/seaweedfs:4.57@sha256:ac75168c58bd25cb9a01ae7e41647373c53a20894ed5696f3aa2d17f12a29e6f server -s3 -s3.config=/etc/silo/s3.json -dir=/data)
    host=$(docker port "$server" 8333/tcp)
    attempts=60
    # The gateway answers 403 to an unsigned request once it is up.
    until [ "$(curl -s -o /dev/null -w '%{http_code}' "http://$host/")" = 403 ]; do
        attempts=$((attempts-1))
        if [ "$attempts" -eq 0 ]; then docker logs "$server"; exit 1; fi
        sleep 1
    done
    export SILO_ENDPOINT="http://$host"
    export SILO_ACCESS_KEY_ID=silo-test
    export SILO_SECRET_ACCESS_KEY=silo-test-secret
fi
"${GO:-go}" test -race -count=1 -tags=integration -run '^TestIntegration' -v .
