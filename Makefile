JAVAC ?= $(if $(MOKA_JAVA_HOME),"$(MOKA_JAVA_HOME)/bin/javac",javac)
JAR ?= $(if $(MOKA_JAVA_HOME),"$(MOKA_JAVA_HOME)/bin/jar",jar)
GO ?= go

WORKER_SRCS := $(shell find worker/src/main -name '*.java' | sort)
WORKER_JAR := cli/worker/moka-worker.jar
MOKA_BIN := cli/moka

.PHONY: all build worker test install link bench setup verify perf test-verification release-check clean

all: build

setup verify perf:
	python3 -Bu project/verification/local.py $@

test-verification:
	python3 -B project/release/test_gate.py
	python3 -B project/verification/test_verification.py

worker: $(WORKER_JAR)

$(WORKER_JAR): $(WORKER_SRCS)
	@rm -rf worker/.build
	@mkdir -p worker/.build/classes $(dir $(WORKER_JAR))
	$(JAVAC) --release 17 -encoding UTF-8 -parameters -d worker/.build/classes $(WORKER_SRCS)
	$(JAR) cf $(WORKER_JAR) -C worker/.build/classes .
	@rm -rf worker/.build

build: $(WORKER_JAR)
	$(GO) build -C cli -o moka .

test: build
	$(GO) vet -C cli ./...
	$(GO) test -C cli -race ./...
	./$(MOKA_BIN) lint worker
	./$(MOKA_BIN) test worker

install: build
	./$(MOKA_BIN) setup
	mkdir -p "$(HOME)/.local/bin"
	install -m 755 $(MOKA_BIN) "$(HOME)/.local/bin/.moka-new"
	mv -f "$(HOME)/.local/bin/.moka-new" "$(HOME)/.local/bin/moka"

link: build
	./$(MOKA_BIN) setup
	mkdir -p "$(HOME)/.local/bin"
	ln -sf "$(CURDIR)/$(MOKA_BIN)" "$(HOME)/.local/bin/moka"

bench: build
	./$(MOKA_BIN) run bench

JAVA21_HOME ?= $(JAVA_HOME)
release-check: worker test-verification
	@set -e; \
	version="$$(sed -n 's/^var mokaVersion = "\(.*\)"/\1/p' cli/main.go)"; \
	baseline="$$(gh api repos/xgrimauu/moka/releases/latest --jq .tag_name)"; \
	sh project/release/package.sh "$$version"; \
	python3 -Bu project/release/check.py "$$version" "$$baseline" "$(JAVA21_HOME)"

clean:
	rm -rf worker/.build $(MOKA_BIN)
