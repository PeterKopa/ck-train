ARG VARIANT="dev-1.26-bookworm"
FROM mcr.microsoft.com/devcontainers/go:${VARIANT}

ARG USERNAME=vscode
ARG BREW_PREFIX=/home/linuxbrew/.linuxbrew

USER root

RUN apt-get update \
	&& apt-get install -y --no-install-recommends build-essential curl file git procps \
	&& rm -rf /var/lib/apt/lists/*

USER ${USERNAME}

ENV NONINTERACTIVE=1
ENV HOMEBREW_PREFIX=${BREW_PREFIX}
ENV PATH=${PATH}:${BREW_PREFIX}/bin:${BREW_PREFIX}/sbin
ENV BREW_BIN=${BREW_PREFIX}/bin/brew

RUN bash -lc 'if ! command -v brew >/dev/null 2>&1; then /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)"; fi'
RUN ${BREW_BIN} analytics off
RUN ${BREW_BIN} install \
	kind \
	kubectl \
	tilt \
	vim \
	golangci-lint \
	act \
	actionlint \
	govulncheck \
	delve \
	gh \
	&& ${BREW_BIN} cleanup --prune=all
RUN echo 'eval "$(/home/linuxbrew/.linuxbrew/bin/brew shellenv)"' >> /home/${USERNAME}/.bashrc \
	&& echo 'eval "$(/home/linuxbrew/.linuxbrew/bin/brew shellenv)"' >> /home/${USERNAME}/.zshrc

