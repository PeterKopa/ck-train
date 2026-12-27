FROM mcr.microsoft.com/devcontainers/base:bookworm@sha256:06701e75787b0b948709e803f95b42cabf37607b1c308c57471d6f0252149d87 AS dev-base

ARG USERNAME=vscode
ARG BREW_PREFIX=/home/linuxbrew/.linuxbrew

USER root

# Intentional mutable inputs: Debian apt packages are pinned only by the
# digest-pinned base image's package repositories, and the Homebrew HEAD
# installer, formulas, and bottles remain upstream inputs below.
RUN apt-get update \
	&& apt-get install -y --no-install-recommends build-essential curl file git procps \
	&& rm -rf /var/lib/apt/lists/*

USER ${USERNAME}

ENV NONINTERACTIVE=1
ENV HOMEBREW_PREFIX=${BREW_PREFIX}
ENV PATH=/usr/local/bin:/home/${USERNAME}/.local/share/mise/shims:${BREW_PREFIX}/bin:${BREW_PREFIX}/sbin:/home/${USERNAME}/go/bin:${PATH}

RUN /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)" \
	&& echo 'eval "$(/home/linuxbrew/.linuxbrew/bin/brew shellenv)"' >> /home/${USERNAME}/.bashrc \
	&& echo 'eval "$(/home/linuxbrew/.linuxbrew/bin/brew shellenv)"' >> /home/${USERNAME}/.zshrc

# Homebrew bootstraps mise and stays available for additional tools.
RUN eval "$(/home/linuxbrew/.linuxbrew/bin/brew shellenv)" \
	&& brew install mise \
	&& brew cleanup --prune=all

COPY --chown=${USERNAME}:${USERNAME} mise.toml /tmp/mise/
RUN cd /tmp/mise \
	&& mise install go \
	&& rm -rf /tmp/mise

FROM dev-base

ARG USERNAME=vscode

USER ${USERNAME}

COPY --chown=${USERNAME}:${USERNAME} mise.toml /tmp/mise/
RUN cd /tmp/mise \
	&& mise install \
	&& for shim in /home/${USERNAME}/.local/share/mise/shims/*; do \
	command_name="$(basename "$shim")" || exit 1; \
	resolved="$(mise which "$command_name" 2>/dev/null)" || continue; \
	test -n "$resolved" || continue; \
	sudo ln -sf "$resolved" "/usr/local/bin/$command_name" || exit 1; \
	done \
	&& for cmd in go kind kubectl tilt golangci-lint govulncheck act helm vim jq arbitre trivy; do \
	test -x "/usr/local/bin/$cmd" || { echo "missing /usr/local/bin/$cmd" >&2; exit 1; }; \
	done \
	&& rm -rf /tmp/mise

