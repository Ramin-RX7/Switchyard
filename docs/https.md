# HTTPS termination

Set `server.tls` to serve HTTPS on the configured `listen` address. Specify the PEM certificate chain in `cert_file` and its matching private key in `key_file`. Put the leaf certificate first in the chain. Switchyard handles incoming TLS, then forwards requests using each backend URL's configured scheme.

The optional `redirect` block starts a separate HTTP listener. Its `origin` is the public HTTPS scheme, host, and optional port, such as `https://proxy.example.com`. Responses use HTTP 308 and preserve the incoming escaped path and query. Configure the public origin explicitly so client-supplied host headers cannot change the redirect destination.

`switchyard check` checks the certificate and key together and validates the redirect settings without opening either listener. Clients still verify the certificate's trust, identity, and validity dates. Relative file paths are resolved from Switchyard's working directory.

Restart the process to change listener addresses, switch between HTTP and HTTPS, replace the certificate or key, or update the redirect origin. A configuration reload can still update routes, backends, and other request settings while the existing listeners keep serving.

## Try HTTPS locally

Build from the repository root, then generate a short-lived test certificate and key in a temporary working directory. The [sample HTTPS config](../examples/https.json) uses ports 8443 and 8080 on loopback and has a built-in health response.

```bash
make build
switchyard_demo_repo="$PWD"
switchyard_demo_dir="$(mktemp -d)"
(
    set -e
    cd "$switchyard_demo_dir"
    openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -nodes -days 1 \
        -subj '/CN=localhost' -addext 'subjectAltName=DNS:localhost,IP:127.0.0.1' \
        -keyout key.pem -out cert.pem
    "$switchyard_demo_repo/Switchyard" check -config "$switchyard_demo_repo/examples/https.json"
    printf '\nIn another terminal, run:\n'
    printf 'curl --fail --location --cacert "%s/cert.pem" http://127.0.0.1:8080/health\n\n' "$switchyard_demo_dir"
    "$switchyard_demo_repo/Switchyard" -config "$switchyard_demo_repo/examples/https.json"
)
```

The curl command follows the redirect and verifies the HTTPS connection against the test certificate. Stop the sample with Ctrl+C before removing the temporary directory.

## SDK

Set `Config.Server.TLS` to a `*TLSConfig` before calling `New`. Both `Proxy.ListenAndServe` and `Server.Run` use the configured certificate and optional redirect listener. With `Proxy.Handler` or `Server.Start`, your own server manages the listeners and TLS.
