ARG VARIANT="bookworm"
FROM mcr.microsoft.com/devcontainers/base:${VARIANT}

ARG USERNAME=vscode
ARG BREW_PREFIX=/home/linuxbrew/.linuxbrew

USER root

RUN apt-get update \
	&& apt-get install -y --no-install-recommends build-essential curl file git procps \
	&& rm -rf /var/lib/apt/lists/*

USER ${USERNAME}

ENV NONINTERACTIVE=1
ENV HOMEBREW_PREFIX=${BREW_PREFIX}
ENV PATH=${BREW_PREFIX}/opt/go/libexec/bin:${BREW_PREFIX}/bin:${BREW_PREFIX}/sbin:${PATH}:/home/${USERNAME}/go/bin

RUN /bin/bash -c "$(curl -fsSL https://raw.githubusercontent.com/Homebrew/install/HEAD/install.sh)" \
	&& echo 'eval "$(/home/linuxbrew/.linuxbrew/bin/brew shellenv)"' >> /home/${USERNAME}/.bashrc \
	&& echo 'eval "$(/home/linuxbrew/.linuxbrew/bin/brew shellenv)"' >> /home/${USERNAME}/.zshrc

# brew-first install policy for dev tooling.
RUN eval "$(/home/linuxbrew/.linuxbrew/bin/brew shellenv)" \
	&& brew update \
	&& brew install \
	go \
	kind \
	kubernetes-cli \
	tilt \
	vim \
	golangci-lint \
	act \
	govulncheck \
	helm \
	copilot-cli \
	&& brew cleanup --prune=all

RUN go install github.com/jdx/jactionlint/v2/cmd/jactionlint@v2.7.2

USER root
