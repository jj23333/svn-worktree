.PHONY: build test bench bench-ext4
build:
	GOMAXPROCS=1 CGO_ENABLED=1 go build -p 1 -trimpath -tags sqlite_omit_load_extension,osusergo,netgo -ldflags='-s -w -linkmode external -extldflags "-static"' -o svn-wt .

test: build
	SVN_WT_TEST_BINARY="$(CURDIR)/svn-wt" GOMAXPROCS=1 go test -count=1 -p 1 -trimpath -tags sqlite_omit_load_extension ./...

bench: build
	benchmarks/run.sh

bench-ext4: build
	benchmarks/run.sh --small-ext4
