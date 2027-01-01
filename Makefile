.PHONY: build check test test-tsan clean run db.init db.drop db.test.init db.test.drop load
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

BLOOD_TEST_ENV = \
	POSTGRES_HOST=localhost POSTGRES_PORT=5432 POSTGRES_USER=postgres \
	POSTGRES_PASSWORD=$(PGPASSWORD) \
	POSTGRES_TEST_CONN="postgres://postgres:$(PGPASSWORD)@localhost:5432/quackfs_test?sslmode=disable" \
	POSTGRES_DB=quackfs_test \
	S3_BUCKET_NAME=quackfs-bucket-test \
	AWS_ENDPOINT_URL=$${AWS_ENDPOINT_URL:-http://localhost:4566} \
	AWS_REGION=$${AWS_REGION:-us-east-1} \
	AWS_ACCESS_KEY_ID=$${AWS_ACCESS_KEY_ID:-test} \
	AWS_SECRET_ACCESS_KEY=$${AWS_SECRET_ACCESS_KEY:-test} \
	AWS_SESSION_TOKEN=$${AWS_SESSION_TOKEN:-test}

build:
	cd blood && $(BLOOD_ENV) blood build op.main -o ../op.exe
	cd blood && $(BLOOD_ENV) blood build quackfs.main -o ../quackfs.exe

# Fast static guardrail: Blood type check and lint.
check:
	cd blood && $(BLOOD_ENV) blood check
	cd blood && $(BLOOD_ENV) blood lint

test: build db.test.drop db.test.init localstack.test.init
	cd blood && $(BLOOD_ENV) $(BLOOD_TEST_ENV) blood test
	$(BLOOD_TEST_ENV) python3 tests/parity/blood_suite.py --binary ./quackfs.exe --op ./op.exe

test-tsan: db.test.drop db.test.init localstack.test.init
	cd blood && $(BLOOD_ENV) $(BLOOD_TEST_ENV) blood test --release --tsan

clean:
	fusermount3 -u /tmp/fuse || true
	rm -f quackfs.exe op.exe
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
	@sudo service postgresql status > /dev/null || sudo service postgresql start
	@psql -h localhost -p 5432 -U postgres -c "DROP DATABASE IF EXISTS quackfs;" || true

db.test.drop:
	@echo "Cleaning PostgreSQL test database"
	@sudo service postgresql status > /dev/null || sudo service postgresql start
	@psql -h localhost -p 5432 -U postgres -c "DROP DATABASE IF EXISTS quackfs_test;" || true

run: clean db.drop build db.init localstack.init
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
