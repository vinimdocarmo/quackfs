FROM debian:bookworm-slim
ARG TARGETARCH
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*
RUN curl -fsSL "https://github.com/duckdb/duckdb/releases/download/v2.0.1/duckdb-cli-linux-${TARGETARCH}.tar.gz" \
      -o /tmp/duckdb.tar.gz && tar -xzf /tmp/duckdb.tar.gz -C /usr/local/bin duckdb && rm /tmp/duckdb.tar.gz
RUN useradd --create-home quack
USER quack
WORKDIR /home/quack
RUN duckdb -batch -bail -c "SET autoinstall_known_extensions=false; INSTALL httpfs; INSTALL quack; LOAD httpfs; LOAD quack;"
COPY serve.sh /usr/local/bin/serve-quack
EXPOSE 9494
ENTRYPOINT ["sh", "/usr/local/bin/serve-quack"]
