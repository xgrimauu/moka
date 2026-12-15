JAVAC ?= javac
JAR ?= jar
GO ?= go

WORKER_SRCS := $(shell find worker/src/main -name '*.java' | sort)
WORKER_JAR := cli/worker/moka-worker.jar
MOKA_BIN := cli/moka

.PHONY: all build worker test install link bench clean

all: build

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
	mkdir -p $(HOME)/.local/bin
	rm -f $(HOME)/.local/bin/moka
	install -m 755 $(MOKA_BIN) $(HOME)/.local/bin/moka

link: build
	mkdir -p $(HOME)/.local/bin
	ln -sf $(CURDIR)/$(MOKA_BIN) $(HOME)/.local/bin/moka

bench: build
	./$(MOKA_BIN) run bench

clean:
	rm -rf worker/.build $(MOKA_BIN)
