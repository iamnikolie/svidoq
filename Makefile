.PHONY: build install uninstall test vet fmt clean integration integration-engine integration-postgres

BIN := svidoq
PREFIX ?= $(HOME)/.local
PKG := github.com/iamnikolie/svidoq/cmd

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X $(PKG).version=$(VERSION)

build:
	go build -ldflags "$(LDFLAGS)" -o $(BIN) .

install: build
	mkdir -p $(PREFIX)/bin
	ln -sf $(CURDIR)/$(BIN) $(PREFIX)/bin/$(BIN)
	@echo "linked $(PREFIX)/bin/$(BIN) -> $(CURDIR)/$(BIN)"

uninstall:
	rm -f $(PREFIX)/bin/$(BIN)

test:
	go test ./...

# Integration tests against throwaway MySQL and MariaDB servers — the two
# engines spell the statement timeout differently, so both are exercised.
# They are skipped by `make test`.
integration:
	$(MAKE) integration-engine IMAGE=mysql:8.4 ADMIN=mysqladmin CLIENT=mysql
	$(MAKE) integration-engine IMAGE=mariadb:10.6 ADMIN=mariadb-admin CLIENT=mariadb

integration-engine:
	docker rm -f svidoq-test >/dev/null 2>&1 || true
	docker run -d --name svidoq-test -e MYSQL_ROOT_PASSWORD=testpw \
		-e MYSQL_DATABASE=billing -p 13399:3306 $(IMAGE) >/dev/null
	@echo "waiting for $(IMAGE)..."
	@until docker exec svidoq-test $(CLIENT) -uroot -ptestpw -e 'SELECT 1' billing >/dev/null 2>&1; do sleep 2; done
	@docker exec -i svidoq-test $(CLIENT) -uroot -ptestpw billing <<< \
		"CREATE TABLE IF NOT EXISTS invoices (id INT PRIMARY KEY AUTO_INCREMENT, client VARCHAR(64), total DECIMAL(10,2)); \
		 INSERT INTO invoices (client,total) VALUES ('a',1),('b',2);" 2>/dev/null || true
	SVIDOQ_TEST_DSN='root:testpw@tcp(127.0.0.1:13399)/billing?parseTime=true' go test ./... -count=1 -run Integration -v
	SVIDOQ_TEST_VIA_SSH=1 SVIDOQ_TEST_DSN='root:testpw@tcp(127.0.0.1:13399)/billing?parseTime=true' go test ./... -count=1 -run Integration -v
	docker rm -f svidoq-test >/dev/null

# Integration tests against a throwaway PostgreSQL 18, directly and over SSH.
integration-postgres:
	docker rm -f svidoq-test-pg >/dev/null 2>&1 || true
	docker run -d --name svidoq-test-pg -e POSTGRES_PASSWORD=testpw -p 127.0.0.1:15433:5432 postgres:18 >/dev/null
	@echo "waiting for postgres:18..."
	@until docker exec svidoq-test-pg pg_isready -U postgres >/dev/null 2>&1; do sleep 1; done
	@sleep 2
	docker exec svidoq-test-pg psql -q -U postgres -c 'CREATE SEQUENCE svidoq_it_seq'
	SVIDOQ_TEST_PG_DSN='postgres://postgres:testpw@127.0.0.1:15433/postgres' go test ./internal/driver/postgres -count=1 -run Integration -v
	SVIDOQ_TEST_VIA_SSH=1 SVIDOQ_TEST_PG_DSN='postgres://postgres:testpw@127.0.0.1:15433/postgres' go test ./internal/driver/postgres -count=1 -run Integration -v
	docker rm -f svidoq-test-pg >/dev/null

vet:
	go vet ./...

fmt:
	gofmt -l -w .

clean:
	rm -f $(BIN)
	rm -rf dist
