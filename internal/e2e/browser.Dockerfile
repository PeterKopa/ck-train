# Derived, loopback-only CDP browser for the opt-in E2E playability suite.
# Renovate updates the pinned base tag and digest through the Dockerfile manager.
FROM chromedp/headless-shell:162.0.8222.0@sha256:5bac7fd95484852a284ca0887232e8792d7c4cd9919f97a29c2ec9a501223a08

LABEL dev.cktrain.e2e.browser.image="derived" \
      dev.cktrain.e2e.browser.source="internal/e2e/browser.Dockerfile"

# Refresh OS packages so the derived image does not inherit known fixable HIGH
# or CRITICAL vulnerabilities from the pinned upstream base image.
RUN apt-get update \
    && DEBIAN_FRONTEND=noninteractive apt-get upgrade -y \
    && rm -rf /var/lib/apt/lists/*

# Own the loopback-only CDP entrypoint instead of patching upstream run.sh.
COPY --chmod=0755 browser-entrypoint.sh /usr/local/bin/ck-train-e2e-browser-entrypoint
ENTRYPOINT ["/usr/local/bin/ck-train-e2e-browser-entrypoint"]
