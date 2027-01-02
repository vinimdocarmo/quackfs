FROM ghcr.io/versity/versitygw:v1.0.15 AS s3
FROM debian:bookworm-slim
ARG TARGETARCH
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates curl fuse3 postgresql-15 python3 && rm -rf /var/lib/apt/lists/*
RUN curl -fsSL "https://github.com/duckdb/duckdb/releases/download/v2.0.1/duckdb-cli-linux-${TARGETARCH}.tar.gz" \
      -o /tmp/duckdb.tar.gz && tar -xzf /tmp/duckdb.tar.gz -C /usr/local/bin duckdb && rm /tmp/duckdb.tar.gz
WORKDIR /root
# Stage the signed extensions without executing DuckDB on the build host.
# DuckDB verifies their signatures when serve.sh loads them.
RUN set -eu; \
    platform="linux_${TARGETARCH}"; \
    extensions=".duckdb/extensions/v2.0.1/${platform}"; \
    mkdir -p "$extensions"; \
    for extension in httpfs quack; do \
      file="${extension}.duckdb_extension"; \
      curl -fsSL "https://extensions.duckdb.org/v2.0.1/${platform}/${file}.gz" -o "${extensions}/${file}.gz"; \
      gunzip "${extensions}/${file}.gz"; \
    done
COPY --from=s3 /app/versitygw /usr/local/bin/versitygw
COPY stage/${TARGETARCH}/ /usr/local/bin/
COPY stage/schema.sql /opt/probe/schema.sql
COPY serve.sh observe.py /opt/probe/
EXPOSE 9494 9495
ENTRYPOINT ["sh", "/opt/probe/serve.sh"]
