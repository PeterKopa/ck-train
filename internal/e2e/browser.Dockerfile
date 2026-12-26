# Derived, loopback-only CDP browser for the opt-in E2E playability suite.
# Renovate updates the pinned base tag and digest through the Dockerfile manager.
FROM chromedp/headless-shell:160.0.8195.45@sha256:4e0b5aa7371da0f37d5aec4287254ee074753ad220a25206332a11459ae2e0b0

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
