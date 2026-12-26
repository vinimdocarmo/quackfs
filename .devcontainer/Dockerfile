#-------------------------------------------------------------------------------------------------------------
# Copyright (c) Microsoft Corporation. All rights reserved.
# Licensed under the MIT License. See https://go.microsoft.com/fwlink/?linkid=2090316 for license information.
#-------------------------------------------------------------------------------------------------------------

FROM ubuntu:focal

RUN apt-get update && export DEBIAN_FRONTEND=noninteractive \
    # Restore man command
    && yes | unminimize 2>&1

ENV LANG="C.UTF-8"

# Install basic build tools
RUN apt-get update \
    && apt-get upgrade -y \
    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
        make \
        unzip \
        build-essential \
        swig3.0 \
        # Required for PostgreSQL
        postgresql-contrib \
        postgresql \
        moreutils \
        zip \
        libgdiplus \
        jq \
        libc6 \
        libgcc1 \
        libgssapi-krb5-2 \
        libncurses5 \
        liblttng-ust0 \
        libssl-dev \
        libstdc++6 \
        zlib1g \
        libuuid1 \
        libunwind8 \
        software-properties-common \
        curl \
        ca-certificates \
        gnupg \
    && rm -rf /var/lib/apt/lists/* \
    && apt-get update \
    && apt-get upgrade -y \
    && add-apt-repository universe \
    && rm -rf /var/lib/apt/lists/*

# Blood's package manager uses git options newer than focal's 2.25 (e.g. `git config --show-scope`).
RUN add-apt-repository -y ppa:git-core/ppa \
    && apt-get update \
    && apt-get install -y --no-install-recommends git \
    && git --version \
    && rm -rf /var/lib/apt/lists/*

# Verify expected build and debug tools are present
RUN apt-get update \
    && apt-get -y install build-essential cmake cppcheck valgrind clang lldb llvm gdb wget \
    # Install tools and shells not in common script
    && apt-get install -yq vim vim-doc xtail software-properties-common libsecret-1-dev \
    # Install libs which is need for this project
    && apt-get install -y fuse3 libfuse3-dev pkg-config python3-pip \
    # Clean up
    && apt-get autoremove -y && apt-get clean -y

# Blood needs Clang 16+ and the matching compiler-rt for sanitized native builds.
# On focal arm64, lld crashes with --icf=safe when linking the TSan runtime.
# Leave lld uninstalled there so Blood uses GNU ld.
RUN curl -fsSL https://apt.llvm.org/llvm-snapshot.gpg.key | gpg --dearmor -o /etc/apt/trusted.gpg.d/llvm.gpg \
    && echo "deb http://apt.llvm.org/focal/ llvm-toolchain-focal-16 main" > /etc/apt/sources.list.d/llvm-16.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends clang-16 libclang-rt-16-dev \
    && if [ "$(dpkg --print-architecture)" = amd64 ]; then \
        apt-get install -y --no-install-recommends lld-16; \
    fi \
    && update-alternatives --install /usr/bin/clang clang /usr/bin/clang-16 100 \
    && update-alternatives --install /usr/bin/clang++ clang++ /usr/bin/clang++-16 100 \
    && clang --version \
    && rm -rf /var/lib/apt/lists/*

# Install the pinned Blood toolchain (SHA-256 verified by the upstream installer).
ARG BLOOD_VERSION=0.0.23
RUN set -eu; \
    tmp="$(mktemp -d)"; \
    chmod 700 "$tmp"; \
    curl -fsSL "https://raw.githubusercontent.com/anomalyco/blood/v${BLOOD_VERSION}/tools/install/install.sh" -o /tmp/blood-install.sh; \
    TMPDIR="$tmp" sh /tmp/blood-install.sh --version "${BLOOD_VERSION}" --root /opt/blood; \
    rm -rf "$tmp" /tmp/blood-install.sh; \
    /opt/blood/bin/blood --version

ENV PATH="/opt/blood/bin:${PATH}" \
    BLOOD_CC="/usr/bin/clang-16"

# Install DuckDB based on architecture
RUN ARCH=$(arch) && \
    if [ "$ARCH" = "aarch64" ]; then \
        DUCKDB_ARCH="aarch64"; \
    elif [ "$ARCH" = "x86_64" ]; then \
        DUCKDB_ARCH="amd64"; \
    else \
        echo "Unsupported architecture: $ARCH"; \
        exit 1; \
    fi && \
    wget -O /tmp/duckdb.zip https://github.com/duckdb/duckdb/releases/download/v1.2.1/duckdb_cli-linux-${DUCKDB_ARCH}.zip && \
    unzip -o /tmp/duckdb.zip -d /usr/local/bin/

# Instal awslocal
RUN pip install awscli
RUN pip install awscli-local

# Default to bash shell (other shells available at /usr/bin/fish and /usr/bin/zsh)
ENV SHELL=/bin/zsh \
    DOCKER_BUILDKIT=1

# Mount for docker-in-docker
VOLUME [ "/var/lib/docker" ]

# [Optional] Install debugger for development of Codespaces - Not in resulting image by default
ARG DeveloperBuild
RUN if [ -z $DeveloperBuild ]; then \
        echo "not including debugger" ; \
    else \
        curl -sSL https://aka.ms/getvsdbgsh | bash /dev/stdin -v latest -l /vsdbg ; \
    fi
