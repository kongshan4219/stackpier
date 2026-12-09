# Local release commands. Run from the backend repository with GNU Make and Bash.
SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.ONESHELL:

# GNU Make treats the base version and optional mode as goals.
usage := Usage: make publish vX.Y.Z [test]
# Make removes assignments (e.g. MODE=test) from MAKECMDGOALS. Only WEB_DIR is configurable.
override cli_vars := $(foreach v,$(.VARIABLES),$(if $(findstring command line,$(origin $(v))),$(v)))
ifneq ($(filter-out WEB_DIR,$(cli_vars)),)
$(error $(usage) (unknown argument: $(filter-out WEB_DIR,$(cli_vars))))
endif
override BASE_VERSION := $(word 2,$(MAKECMDGOALS))
ifeq ($(filter v%,$(BASE_VERSION)),)
$(error $(usage))
endif
ifeq ($(MAKECMDGOALS),publish $(BASE_VERSION) test)
override PRERELEASE := true
else ifeq ($(MAKECMDGOALS),publish $(BASE_VERSION))
override PRERELEASE := false
else
$(error $(usage))
endif
v%: ; @:
.PHONY: test
test: ; @:

WEB_DIR ?= ../stackpier-web
export BASE_VERSION PRERELEASE WEB_DIR
GITHUB_HOST := github.com
REPO := kongshan4219/stackpier
RELEASE_REPO := $(GITHUB_HOST)/$(REPO)
ASSET := stackpier-linux-amd64

.PHONY: publish
publish:
	@[[ $$BASE_VERSION =~ ^v[0-9]+\.[0-9]+\.[0-9]+$$ ]] || { echo '$(usage)' >&2; exit 2; }
	tag=$$BASE_VERSION
	latest=true
	if [[ $$PRERELEASE == true ]]; then tag+=-pre; latest=false; fi
	root=$$(pwd -P)
	commit=$$(git rev-parse --verify 'HEAD^{commit}')
	ref="refs/tags/$$tag"
	repository="https://$(RELEASE_REPO).git"
	remote_tag_oid() {
	  git ls-remote --refs "$$repository" "$$ref" | awk -v ref="$$ref" '$$2 == ref { print $$1 }'
	}
	local_tag=$$(git tag --list "$$tag")
	[[ -z $$local_tag ]] || { echo "Local tag $$tag already exists" >&2; exit 1; }
	remote_oid=$$(remote_tag_oid)
	[[ -z $$remote_oid ]] || { echo "Remote tag $$tag already exists" >&2; exit 1; }
	# A draft can exist even before its Git tag does.
	release_id=$$(gh api --hostname $(GITHUB_HOST) --paginate 'repos/$(REPO)/releases?per_page=100' \
	  --jq ".[] | select(.tag_name == \"$$tag\") | .id")
	[[ -z $$release_id ]] || { echo "Release $$tag already exists" >&2; exit 1; }
	web=$$(cd "$$WEB_DIR" && pwd -P)
	mkdir -p bin/releases
	work=$$(mktemp -d "$$root/bin/releases/.build-XXXXXXXX")
	trap 'cd "$$root" && rm -rf -- "$$work"' EXIT
	mkdir -p "$$work/src" "$$work/assets"
	git archive "$$commit" cmd internal go.mod go.sum scripts/install.sh | tar -xf - -C "$$work/src"
	ui="$$work/src/internal/webui/dist"
	mkdir -p "$$ui"
	(cd "$$web" && npm run build -- --outDir "$$ui" --emptyOutDir)
	test -s "$$ui/index.html"
	(cd "$$work/src" && go test -tags webui ./... -count=1 && \
	  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -tags webui -o "$$work/assets/$(ASSET)" ./cmd/stackpier)
	sed "s/^release_version=''$$/release_version='$$tag'/" "$$work/src/scripts/install.sh" > "$$work/assets/install.sh"
	grep -Fxq "release_version='$$tag'" "$$work/assets/install.sh"
	(cd "$$work/assets" && sha256sum $(ASSET) install.sh > SHA256SUMS && sha256sum -c SHA256SUMS)
	git tag -a "$$tag" "$$commit" -m "StackPier $$tag"
	tag_oid=$$(git rev-parse --verify "$$ref^{tag}")
	tagged_commit=$$(git rev-parse --verify "$$tag_oid^{commit}")
	[[ $$tagged_commit == "$$commit" ]] || { echo "Local tag $$tag changed after creation" >&2; exit 1; }
	# An up-to-date push can mean another publisher created the identical tag during the build.
	git -c push.followTags=false push --porcelain "$$repository" "$$tag_oid:$$ref" | \
	  awk -F '\t' '{print} $$1 == "*" { created = 1 } END { exit !created }'
	remote_oid=$$(remote_tag_oid)
	[[ $$remote_oid == "$$tag_oid" ]] || { echo "Remote tag $$tag changed after push" >&2; exit 1; }
	out="$$root/bin/releases/$$tag"
	mkdir -p "$$out"
	cp "$$work/assets/$(ASSET)" "$$work/assets/install.sh" "$$work/assets/SHA256SUMS" "$$out/"
	printf 'Package ready: %s\n' "$$out"
	cd "$$work/assets"
	gh release create "$$tag" $(ASSET) install.sh SHA256SUMS --repo $(RELEASE_REPO) \
	  --verify-tag --draft --prerelease=$$PRERELEASE --title "StackPier $$tag" --notes "StackPier $$tag (Linux amd64)"
	verify="$$work/verify"
	mkdir "$$verify"
	gh release download "$$tag" --repo $(RELEASE_REPO) --dir "$$verify" \
	  --pattern $(ASSET) --pattern install.sh --pattern SHA256SUMS
	cmp SHA256SUMS "$$verify/SHA256SUMS"
	(cd "$$verify" && sha256sum -c SHA256SUMS)
	gh release edit "$$tag" --repo $(RELEASE_REPO) --draft=false --prerelease=$$PRERELEASE --latest=$$latest
