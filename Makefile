.PHONY: build test clean run db.init db.drop db.test.init db.test.drop check
.PHONY: check-blood build-blood build-op-blood build-op-go test-blood test-blood-tsan parity op-parity
.PHONY: localstack.start localstack.init localstack.test.init localstack.drop

.DEFAULT_GOAL := run

# Set default PGPASSWORD if not defined
PGPASSWORD ?= password
export PGPASSWORD

# Blood toolchain settings (Clang 18 in the Dev Container/CI).
BLOOD_CC ?= /usr/bin/clang-18
BLOOD_TOOLCHAIN_AUTO ?= 1
BLOOD_JOBS ?= 1
BLOOD_ENV = BLOOD_TOOLCHAIN_AUTO=$(BLOOD_TOOLCHAIN_AUTO) BLOOD_CC=$(BLOOD_CC) BLOOD_JOBS=$(BLOOD_JOBS)
TEST_SCHEMA = ./db/schema.sql

# 4.14.0 is the last LocalStack image that starts without LOCALSTACK_AUTH_TOKEN.
# The next release, 2026.3.0, exits 55 when that token is unset.
LOCALSTACK_IMAGE := localstack/localstack:4.14.0
LOCALSTACK_CONTAINER ?= localstack

SQLC_VERSION ?= v1.28.0

build:
	GOEXPERIMENT=synctest go build -o quackfs.exe ./cmd/quackfs

# check is the fast static guardrail (format + sqlc drift + vet). Run it where
# bazil.org/fuse compiles: the Dev Container or CI's Linux runner, not the
# macOS host.
check:
	@command -v sqlc >/dev/null 2>&1 || { echo "sqlc not found; run 'make install'" >&2; exit 1; }
	@files="$$(gofmt -l $$(find cmd internal db pkg -name '*.go' -type f))"; \
	if [ -n "$$files" ]; then echo "gofmt needed on:"; echo "$$files"; exit 1; fi
	@tmp=$$(mktemp -d); \
	trap 'rm -rf "$$tmp"' EXIT; \
	cp -a db/sqlc "$$tmp/sqlc" || exit 1; \
	sqlc generate || exit 1; \
	if ! diff -ru "$$tmp/sqlc" db/sqlc; then \
		echo "sqlc generated files are out of date; run 'sqlc generate' and commit db/sqlc" >&2; \
		exit 1; \
	fi
	go vet ./...

test: db.test.drop db.test.init localstack.test.init
	# Using -test.shuffle to get a deterministic order of tests for now
	S3_BUCKET_NAME=quackfs-bucket-test GOEXPERIMENT=synctest go test -failfast -timeout 30s -p 1 -race -shuffle on -v ./... $(TEST)

clean: db.drop
	fusermount3 -u /tmp/fuse || true
	rm -f quackfs.exe op.go.exe op.blood.exe
	rm -rf /tmp/fuse

db.init:
	@echo "Setting up PostgreSQL database if not already running"
	@sudo service postgresql status > /dev/null || sudo service postgresql start
	@for i in {1..10}; do pg_isready -h localhost -p 5432 -U postgres && break || sleep 1; done
	@if ! psql -h localhost -p 5432 -U postgres -lqt | cut -d \| -f 1 | grep -qw quackfs; then \
		echo "Creating quackfs database..."; \
		psql -h localhost -p 5432 -U postgres -c "CREATE DATABASE quackfs;"; \
		psql -h localhost -p 5432 -U postgres -c "GRANT ALL PRIVILEGES ON DATABASE quackfs TO postgres;"; \
	else \
		echo "Database quackfs already exists"; \
	fi

	@psql -h localhost -p 5432 -U postgres -d quackfs -v ON_ERROR_STOP=1 --single-transaction -f ./db/schema.sql;

db.test.init:
	@echo "Setting up PostgreSQL test database if not already running"
	# @sudo service postgresql status > /dev/null || sudo service postgresql start
	@for i in {1..10}; do pg_isready -h localhost -p 5432 -U postgres && break || sleep 1; done
	@if ! psql -h localhost -p 5432 -U postgres -lqt | cut -d \| -f 1 | grep -qw quackfs_test; then \
		echo "Creating quackfs_test database..."; \
		psql -h localhost -p 5432 -U postgres -c "CREATE DATABASE quackfs_test;"; \
		psql -h localhost -p 5432 -U postgres -c "GRANT ALL PRIVILEGES ON DATABASE quackfs_test TO postgres;"; \
	else \
		echo "Database quackfs_test already exists"; \
	fi

	@psql -h localhost -p 5432 -U postgres -d quackfs_test -v ON_ERROR_STOP=1 --single-transaction -f $(TEST_SCHEMA);

db.drop:
	@echo "Cleaning PostgreSQL database"
	@psql -h localhost -p 5432 -U postgres -c "DROP DATABASE IF EXISTS quackfs;" || true

db.test.drop:
	@echo "Cleaning PostgreSQL test database"
	@psql -h localhost -p 5432 -U postgres -c "DROP DATABASE IF EXISTS quackfs_test;" || true

run: clean build db.init localstack.init
	mkdir -p /tmp/fuse
	./quackfs.exe -mount /tmp/fuse

load:
	./duckdb.sh
	duckdb -f ./duckdb.sql /tmp/fuse/db.duckdb

localstack.start:
	@set -e; \
	cid=$$(docker inspect --type container --format '{{.Id}}' "$(LOCALSTACK_CONTAINER)" 2>/dev/null) || cid=; \
	if [ -z "$$cid" ]; then \
		echo "Starting LocalStack container..."; \
		docker run \
			--rm -d --name "$(LOCALSTACK_CONTAINER)" \
			-p 127.0.0.1:4566:4566 \
			-p 127.0.0.1:4510-4559:4510-4559 \
			-v /var/run/docker.sock:/var/run/docker.sock \
			$(LOCALSTACK_IMAGE); \
	elif [ "$$(docker inspect --format '{{.State.Running}}' "$$cid")" != true ]; then \
		docker start "$$cid"; \
	fi; \
	for attempt in $$(seq 1 60); do \
		if timeout 2 docker exec "$(LOCALSTACK_CONTAINER)" awslocal s3 ls >/dev/null 2>&1; then exit 0; fi; \
		sleep 0.5; \
	done; \
	echo "LocalStack did not become ready on localhost:4566" >&2; exit 1

localstack.init: localstack.start
	@if ! docker exec "$(LOCALSTACK_CONTAINER)" awslocal s3 ls | grep " quackfs-bucket$$" > /dev/null; then \
		echo "Creating quackfs-bucket..."; \
		docker exec "$(LOCALSTACK_CONTAINER)" awslocal s3 mb s3://quackfs-bucket; \
	else \
		echo "quackfs-bucket already exists."; \
	fi

localstack.test.init: localstack.start
	@if [ -z "$$(docker exec "$(LOCALSTACK_CONTAINER)" awslocal s3 ls | grep ' quackfs-bucket-test$$')" ]; then \
		echo "Creating test bucket quackfs-bucket-test..."; \
		docker exec "$(LOCALSTACK_CONTAINER)" awslocal s3 mb s3://quackfs-bucket-test; \
	else \
		echo "quackfs-bucket-test already exists. Let's clean it."; \
		docker exec "$(LOCALSTACK_CONTAINER)" awslocal s3 rm s3://quackfs-bucket-test --recursive; \
		docker exec "$(LOCALSTACK_CONTAINER)" awslocal s3 mb s3://quackfs-bucket-test; \
	fi

localstack.drop:
	@if [ -n "$$(docker ps -q -f name=localstack)" ]; then \
		echo "Stopping LocalStack container..."; \
		docker stop localstack || true; \
		echo "Removing LocalStack container..."; \
		docker rm --force localstack || true; \
	fi

install:
	go install github.com/sqlc-dev/sqlc/cmd/sqlc@$(SQLC_VERSION)

# ---- Blood rewrite targets ----

check-blood:
	cd blood && $(BLOOD_ENV) blood check
	cd blood && $(BLOOD_ENV) blood lint

build-blood: build-op-blood
	cd blood && $(BLOOD_ENV) blood build quackfs.main -o ../quackfs.blood.exe

build-op-blood:
	cd blood && $(BLOOD_ENV) blood build op.main -o ../op.blood.exe

build-op-go:
	GOEXPERIMENT=synctest go build -o op.go.exe ./cmd/op

test-blood test-blood-tsan: TEST_SCHEMA = tests/parity/fixtures/schema-write-and-checkpoint.sql

test-blood: db.test.drop db.test.init localstack.test.init
	cd blood && $(BLOOD_ENV) \
		POSTGRES_HOST=localhost POSTGRES_PORT=5432 POSTGRES_USER=postgres \
		POSTGRES_PASSWORD=$(PGPASSWORD) \
		POSTGRES_TEST_CONN="postgres://postgres:$(PGPASSWORD)@localhost:5432/quackfs_test?sslmode=disable" \
		POSTGRES_DB=quackfs_test \
		S3_BUCKET_NAME=quackfs-bucket-test \
		AWS_ENDPOINT_URL=$${AWS_ENDPOINT_URL:-http://localhost:4566} \
		AWS_REGION=$${AWS_REGION:-us-east-1} \
		AWS_ACCESS_KEY_ID=$${AWS_ACCESS_KEY_ID:-test} \
		AWS_SECRET_ACCESS_KEY=$${AWS_SECRET_ACCESS_KEY:-test} \
		AWS_SESSION_TOKEN=$${AWS_SESSION_TOKEN:-test} \
		blood test

test-blood-tsan: db.test.drop db.test.init localstack.test.init
	cd blood && $(BLOOD_ENV) \
		POSTGRES_HOST=localhost POSTGRES_PORT=5432 POSTGRES_USER=postgres \
		POSTGRES_PASSWORD=$(PGPASSWORD) \
		POSTGRES_TEST_CONN="postgres://postgres:$(PGPASSWORD)@localhost:5432/quackfs_test?sslmode=disable" \
		POSTGRES_DB=quackfs_test \
		S3_BUCKET_NAME=quackfs-bucket-test \
		AWS_ENDPOINT_URL=$${AWS_ENDPOINT_URL:-http://localhost:4566} \
		AWS_REGION=$${AWS_REGION:-us-east-1} \
		AWS_ACCESS_KEY_ID=$${AWS_ACCESS_KEY_ID:-test} \
		AWS_SECRET_ACCESS_KEY=$${AWS_SECRET_ACCESS_KEY:-test} \
		AWS_SESSION_TOKEN=$${AWS_SESSION_TOKEN:-test} \
		blood test --release --tsan

parity: build-blood
	python3 tests/parity/parity.py $(if $(SLICE),--slice $(SLICE),)

op-parity: build build-blood build-op-go
	python3 tests/parity/op_cli.py --blood-op ./op.blood.exe --go-op ./op.go.exe --blood-mount ./quackfs.blood.exe --go-mount ./quackfs.exe
