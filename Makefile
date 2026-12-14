.PHONY: build test clean run db.init db.drop db.test.init db.test.drop

.DEFAULT_GOAL := run

# Set default PGPASSWORD if not defined
PGPASSWORD ?= password
export PGPASSWORD

# 4.14.0 is the last LocalStack image that starts without LOCALSTACK_AUTH_TOKEN.
# The next release, 2026.3.0, exits 55 when that token is unset.
LOCALSTACK_IMAGE := localstack/localstack:4.14.0

build:
	GOEXPERIMENT=synctest go build -o quackfs.exe ./cmd/quackfs

test: db.test.drop db.test.init localstack.test.init
	# Using -test.shuffle to get a deterministic order of tests for now
	S3_BUCKET_NAME=quackfs-bucket-test GOEXPERIMENT=synctest go test -failfast -timeout 5s -p 1 -race -shuffle on -v ./... $(TEST)

clean: db.drop
	fusermount3 -u /tmp/fuse || true
	rm -f quackfs.exe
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

	@psql -h localhost -p 5432 -U postgres -d quackfs -f ./db/schema.sql;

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

	@psql -h localhost -p 5432 -U postgres -d quackfs_test -f ./db/schema.sql;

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

localstack.init:
	@cid=$$(docker ps -q -f name=localstack | head -n 1); \
	if [ -z "$$cid" ]; then \
		echo "Starting LocalStack container..."; \
		docker run \
			--rm -d --name localstack \
			-p 127.0.0.1:4566:4566 \
			-p 127.0.0.1:4510-4559:4510-4559 \
			-v /var/run/docker.sock:/var/run/docker.sock \
			$(LOCALSTACK_IMAGE); \
		cid=$$(docker ps -q -f name=localstack | head -n 1); \
	fi; \
	if ! docker exec $$cid awslocal s3 ls | grep " quackfs-bucket$$" > /dev/null; then \
		echo "Creating quackfs-bucket..."; \
		docker exec $$cid awslocal s3 mb s3://quackfs-bucket; \
	else \
		echo "quackfs-bucket already exists."; \
	fi

localstack.test.init:
	@cid=$$(docker ps -q -f name=localstack | head -n 1); \
	if [ -z "$$cid" ]; then \
		echo "Starting LocalStack container for tests..."; \
		docker run \
			--rm -d --name localstack \
			-p 127.0.0.1:4566:4566 \
			-p 127.0.0.1:4510-4559:4510-4559 \
			-v /var/run/docker.sock:/var/run/docker.sock \
			$(LOCALSTACK_IMAGE); \
		cid=$$(docker ps -q -f name=localstack | head -n 1); \
	else \
		echo "LocalStack container is already running."; \
	fi; \
	if [ -z "$$(docker exec $$cid awslocal s3 ls | grep quackfs-bucket-test)" ]; then \
		echo "Creating test bucket quackfs-bucket-test..."; \
		docker exec $$cid awslocal s3 mb s3://quackfs-bucket-test; \
	else \
		echo "quackfs-bucket-test already exists. Let's clean it."; \
		docker exec $$cid awslocal s3 rm s3://quackfs-bucket-test --recursive; \
		docker exec $$cid awslocal s3 mb s3://quackfs-bucket-test; \
	fi

localstack.drop:
	@if [ -n "$$(docker ps -q -f name=localstack)" ]; then \
		echo "Stopping LocalStack container..."; \
		docker stop localstack || true; \
		echo "Removing LocalStack container..."; \
		docker rm --force localstack || true; \
	fi

install:
	go install github.com/sqlc-dev/sqlc/cmd/sqlc@latest
