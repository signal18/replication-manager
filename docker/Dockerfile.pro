# syntax=docker/dockerfile:1
FROM golang:1.26-bookworm AS builder

RUN mkdir -p /go/src/github.com/signal18/replication-manager
WORKDIR /go/src/github.com/signal18/replication-manager
# cmake: the assistant plugin (enterprise, signer source) links llama.cpp, built by its build.sh
RUN apt-get update && apt-get -y install curl ca-certificates cmake && \
    curl -fsSL https://deb.nodesource.com/setup_22.x | bash - && \
    apt-get install -y nodejs && \
    rm -rf /var/lib/apt/lists/*
COPY . .
# ON in the official builds (#2519): the enterprise plugins are built, their list checked below
ARG PLUGIN_ENTERPRISE="OFF"
ARG PLUGIN_PUSH="OFF"
ARG PLUGIN_CHANNEL="release"
# The signer credentials are build secrets, never build arguments: an argument is recorded in
# the image provenance published with the image, a secret is not. Without them the build
# signs with a local key (public plugins only).
RUN --mount=type=secret,id=plugin_signer_user,env=PLUGIN_SIGNER_USER \
    --mount=type=secret,id=plugin_signer_token,env=PLUGIN_SIGNER_TOKEN \
    make pro cli PLUGIN_ENTERPRISE="$PLUGIN_ENTERPRISE" PLUGIN_PUSH="$PLUGIN_PUSH" PLUGIN_CHANNEL="$PLUGIN_CHANNEL"
RUN go install github.com/moul/gotty-client/cmd/gotty-client@v1.10.0

# sysbench from upstream at a pinned commit: the Debian package cannot use TLS without a
# client certificate (#2235)
FROM debian:bookworm-slim AS sysbench
COPY docker/build-sysbench.sh /build-sysbench.sh
RUN sh /build-sysbench.sh && rm -rf /var/lib/apt/lists/*

FROM debian:bookworm-slim

ENV PROXYSQL_VERSION=2.7.3
ENV MARIADB_VERSION=11.4
ENV MYDUMPER_VERSION=1.0.19-1
# One build (#2444): one server binary; the image sets its install profile
# (the defaults of the old pro flavour) and the package layout.
ENV REPLICATION_MANAGER_INSTALL_PROFILE=pro
ENV REPLICATION_MANAGER_INSTALL_LAYOUT=package

RUN mkdir -p \
        /etc/replication-manager \
        /etc/replication-manager/cluster.d \
        /var/lib/replication-manager \
        /var/lib/replication-manager/conf \
        /var/lib/replication-manager/recover

RUN apt-get update && apt-get -y  install apt-transport-https curl \
 && mkdir -p /etc/apt/keyrings && curl -o /etc/apt/keyrings/mariadb-keyring.pgp 'https://mariadb.org/mariadb_release_signing_key.pgp'

COPY --from=builder /go/src/github.com/signal18/replication-manager/etc/local/config.toml.docker /etc/replication-manager/config.toml
COPY --from=builder /go/src/github.com/signal18/replication-manager/share /usr/share/replication-manager/
COPY --from=builder /go/src/github.com/signal18/replication-manager/build/binaries/replication-manager /usr/bin/replication-manager
# the flavour name scripts and older commands call: a symlink to the one binary
RUN ln -sfn replication-manager /usr/bin/replication-manager-pro
COPY --from=builder /go/src/github.com/signal18/replication-manager/build/binaries/replication-manager-cli /usr/bin/replication-manager-cli
COPY --from=builder /go/bin/gotty-client /usr/local/bin/gotty-client

RUN curl -LsS https://r.mariadb.com/downloads/mariadb_repo_setup | bash -s -- --mariadb-server-version="mariadb-$MARIADB_VERSION" --skip-maxscale
RUN apt-get update && apt-get -y install mydumper ca-certificates restic mariadb-client=1:11* mariadb-plugin-spider haproxy \
    libmariadb-dev fuse libpq5 libaio1 curl wget openssh-client libatomic1 libglib2.0 libpcre3 adduser libfontconfig1 \
  && curl -LO https://dl.grafana.com/oss/release/grafana_8.1.1_amd64.deb && dpkg -i grafana_8.1.1_amd64.deb && rm -f grafana_8.1.1_amd64.deb \
  && curl -LO https://github.com/sysown/proxysql/releases/download/v$PROXYSQL_VERSION/proxysql_$PROXYSQL_VERSION-debian12_amd64.deb && dpkg -i proxysql_$PROXYSQL_VERSION-debian12_amd64.deb \
  && curl -LO https://github.com/mydumper/mydumper/releases/download/v$MYDUMPER_VERSION/mydumper_$MYDUMPER_VERSION.bookworm_amd64.deb && dpkg -i mydumper_$MYDUMPER_VERSION.bookworm_amd64.deb \
  && rm -f *.deb && rm -rf /var/lib/mysql/*
COPY --from=sysbench /sysbench/usr/ /usr/
COPY docker/docker-entrypoint.sh /usr/local/bin/docker-entrypoint.sh
COPY --from=builder /go/src/github.com/signal18/replication-manager/etc/local/config.toml.docker /usr/share/replication-manager/config.toml.default
# A public image: never the enterprise plugin binaries (#2519); built with
# them (PLUGIN_ENTERPRISE=ON), their list must be there
ARG PLUGIN_ENTERPRISE="OFF"
RUN req=; [ "$PLUGIN_ENTERPRISE" = "ON" ] && req=--require; \
    sh /usr/share/replication-manager/scripts/check_no_enterprise_binaries.sh $req /usr/share/replication-manager/plugins/enterprise-plugins.list /
RUN chmod +x /usr/local/bin/docker-entrypoint.sh
ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["replication-manager", "monitor", "--http-server"]
EXPOSE 10001
