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
	$(MAKE) integration-engine NAME=svidoq-test-maria PORT=13398 IMAGE=mariadb:10.6 ADMIN=mariadb-admin CLIENT=mariadb

integration-engine: NAME ?= svidoq-test
integration-engine: PORT ?= 13399
integration-engine:
	docker rm -f $(NAME) >/dev/null 2>&1 || true
	docker run -d --name $(NAME) -e MYSQL_ROOT_PASSWORD=testpw \
		-e MYSQL_DATABASE=billing -p $(PORT):3306 $(IMAGE) >/dev/null
	@echo "waiting for $(IMAGE)..."
	@until docker exec $(NAME) $(CLIENT) -uroot -ptestpw -e 'SELECT 1' billing >/dev/null 2>&1; do sleep 2; done
	@docker exec -i $(NAME) $(CLIENT) -uroot -ptestpw billing <<< \
		"CREATE TABLE IF NOT EXISTS invoices (id INT PRIMARY KEY AUTO_INCREMENT, client VARCHAR(64), total DECIMAL(10,2)); \
		 INSERT INTO invoices (client,total) VALUES ('a',1),('b',2);" 2>/dev/null || true
	@docker exec -i $(NAME) $(CLIENT) -uroot -ptestpw billing <<< \
		'CREATE TABLE `odd``name` (a INT NOT NULL, b INT NOT NULL, note TEXT, PRIMARY KEY (b, a), FOREIGN KEY (a) REFERENCES invoices (id))'
	SVIDOQ_TEST_DSN='root:testpw@tcp(127.0.0.1:$(PORT))/billing?parseTime=true' go test ./... -count=1 -run Integration -v
	SVIDOQ_TEST_VIA_SSH=1 SVIDOQ_TEST_DSN='root:testpw@tcp(127.0.0.1:$(PORT))/billing?parseTime=true' go test ./... -count=1 -run Integration -v
	docker rm -f $(NAME) >/dev/null

# Integration tests against a throwaway PostgreSQL 18, directly and over SSH.
integration-postgres:
	docker rm -f svidoq-test-pg >/dev/null 2>&1 || true
	docker run -d --name svidoq-test-pg -e POSTGRES_PASSWORD=testpw -p 127.0.0.1:15433:5432 postgres:18 >/dev/null
	@echo "waiting for postgres:18..."
	@until docker exec svidoq-test-pg pg_isready -U postgres >/dev/null 2>&1; do sleep 1; done
	@sleep 2
	docker exec svidoq-test-pg psql -q -U postgres -c 'CREATE SEQUENCE svidoq_it_seq'
	docker exec svidoq-test-pg psql -q -U postgres -c 'CREATE TABLE svidoq_it (x int, y int, PRIMARY KEY (y, x))' \
		-c 'CREATE SCHEMA audit' \
		-c 'CREATE TABLE audit."Odd""Name" (a int, b int, note text, PRIMARY KEY (b, a), FOREIGN KEY (a, b) REFERENCES svidoq_it (y, x))'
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
