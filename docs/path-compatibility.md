# Single-host application compatibility

A successful GET of the login document does not establish that the login flow works. Check the assets and runtime requests in a browser. Keep unrelated applications on separate origins if they do not trust one another.

## Local smoke test

The test ran three unmodified applications on loopback, then connected them to one real Envoy process and one route-sync instance through a mock OpenShell Gateway. It used the Helm bootstrap, gateway path mode, three discovered labels and one HTTPS origin on test port 8443. Each app served its usual root path. No application-specific rules were added to Envoy.

The test inspected GET responses and opened each login page in a separate tab in a clean headless Chrome context with service workers blocked. It compared the proxied pages with direct access, without submitting credentials. The baseline returned 200, displayed a password field and had no failed HTTP requests for each app. The table records this run, not a compatibility guarantee.

| Application | Document behind Envoy | Browser result |
| --- | --- | --- |
| Pi Web 0.25.0 | 307 to the prefixed login URL, then 200. The filter prefixed 22 HTML links. | Password field visible. Eight requests failed outside the mount, including `/_next/static` and `/icons/icon-192.png`. |
| Jupyter Server 2.21.3 | Login page 200. Seven HTML links were prefixed. The cookie path included the mount. | Password field visible. No failed HTTP requests observed on the login page. |
| Grafana 13.4.1 | 302 to the prefixed login URL, then a chunked 200 page. The base URL was prefixed. | No password field observed in the test window. A request under `/ofrep/v1` returned 404. |

For each app the sampled stylesheet and an explicit GET of a prefixed API endpoint returned 200. The same API paths without a service label returned 404. [Pi Web's login code](https://github.com/agegr/pi-web/blob/9e1f32bed86f9b2c9f0bfb98d66d37d00fe628ff/app/login/page.tsx#L33) also submits to a root-relative URL. The HTML filter cannot change that JavaScript call. These results do not cover a live OpenShell cluster, authenticated sessions, notebooks or dashboard functionality.

## Check a new service

1. Publish the service and open `https://<public-host>/<discovered-label>/` with the trailing slash. Keep another service open to check that switching tabs does not affect routing.
2. Inspect redirect destinations and the Path attribute of new cookies. A root-scoped `__Host-` cookie is intentionally unchanged.
3. Check the final document, stylesheets, scripts and network requests independently. A URL generated in JavaScript must already include the mount. Compare a failed request to the same path under the service label.
4. Check content type, encoding, size and cache directives before expecting HTML changes. See [filter limits](../README.md#dynamic-applications).

Run `make test integration` from the repository root for the automated fixture tests. These use synthetic HTML, cookies, chunked responses and oversized pages and do not require installing the three applications.
