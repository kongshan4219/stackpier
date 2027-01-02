# Local release commands. Run from the repository root with GNU Make and Bash.
SHELL := bash
.SHELLFLAGS := -eu -o pipefail -c
.ONESHELL:

# GNU Make treats the base version and optional mode as goals.
usage := Usage: make publish vX.Y.Z [test]
# Make removes assignments (e.g. MODE=test) from MAKECMDGOALS.
override cli_vars := $(strip $(foreach v,$(.VARIABLES),$(if $(findstring command line,$(origin $(v))),$(v))))
ifneq ($(cli_vars),)
$(error $(usage) (unknown argument: $(cli_vars)))
endif
ifneq ($(MAKECMDGOALS),check-no-python-runtime)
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
endif
v%: ; @:
.PHONY: test
test: ; @:

export BASE_VERSION PRERELEASE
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
	mkdir -p bin/releases
	out="$$root/bin/releases/$$tag"
	[[ ! -e $$out && ! -L $$out ]] || { echo "Package path already exists: $$out" >&2; exit 1; }
	# Keep snapshots outside release inputs even if the process cannot run EXIT.
	work=$$(mktemp -d "$$root/bin/.build-XXXXXXXX")
	trap 'cd "$$root" && rm -rf -- "$$work"' EXIT
	# A cross-device mv would copy files into the release directory one by one.
	stage_device=$$(stat -c %d "$$work")
	[[ $$stage_device == $$(stat -Lc %d bin/releases) ]] || { echo 'Release staging requires the same filesystem' >&2; exit 1; }
	# Keep UTF-8 release notes out of the Windows Make shell command line.
	notes=()
	if [[ $$tag == v0.6.0 || $$tag == v0.7.0 || $$tag == v0.7.1 || $$tag == v0.7.2 || $$tag == v0.8.0 || $$tag == v0.8.1 || $$tag == v0.8.2 || $$tag == v0.9.0 || $$tag == v0.10.0 || $$tag == v0.10.1 || $$tag == v0.10.2 || $$tag == v0.10.3 || $$tag == v0.10.4 || $$tag == v0.11.0 ]]; then
	  git show "$$commit:scripts/release-notes/$$tag.md" > "$$work/notes.md"
	  test -s "$$work/notes.md"
	  notes=(--notes-file "$$work/notes.md")
	fi
	mkdir -p "$$work/src" "$$work/assets"
	git archive "$$commit" web cmd internal go.mod go.sum scripts/install.sh | tar -xf - -C "$$work/src"
	(cd "$$work/src/web"
	  [[ -s package-lock.json ]] || { echo "Missing web/package-lock.json in $$commit" >&2; exit 1; }
	  npm ci --include=dev
	  npm run build -- --outDir ../internal/webui/dist --emptyOutDir)
	test -s "$$work/src/internal/webui/dist/index.html"
	(cd "$$work/src" && go test -tags webui ./... -count=1 && \
	  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -tags webui -o "$$work/assets/$(ASSET)" ./cmd/stackpier)
	sed "s/^release_version=''$$/release_version='$$tag'/" "$$work/src/scripts/install.sh" > "$$work/assets/install.sh"
	grep -Fxq "release_version='$$tag'" "$$work/assets/install.sh"
	(cd "$$work/assets" && sha256sum $(ASSET) install.sh > SHA256SUMS && sha256sum -c SHA256SUMS)
	# Keep uploads and verification independent of the local package after publication.
	cp -R -- "$$work/assets" "$$work/package"
	git tag -a "$$tag" "$$commit" -m "StackPier $$tag"
	tag_oid=$$(git rev-parse --verify "$$ref^{tag}")
	tagged_commit=$$(git rev-parse --verify "$$tag_oid^{commit}")
	[[ $$tagged_commit == "$$commit" ]] || { echo "Local tag $$tag changed after creation" >&2; exit 1; }
	# An up-to-date push can mean another publisher created the identical tag during the build.
	git -c push.followTags=false push --porcelain "$$repository" "$$tag_oid:$$ref" | \
	  awk -F '\t' '{print} $$1 == "*" { created = 1 } END { exit !created }'
	remote_oid=$$(remote_tag_oid)
	[[ $$remote_oid == "$$tag_oid" ]] || { echo "Remote tag $$tag changed after push" >&2; exit 1; }
	# Never merge into a directory created during the build. mv -n may skip with success.
	mv -Tn -- "$$work/package" "$$out"
	[[ ! -d $$work/package ]] || { echo "Package path already exists: $$out" >&2; exit 1; }
	printf 'Package ready: %s\n' "$$out"
	cd "$$work/assets"
	gh release create "$$tag" $(ASSET) install.sh SHA256SUMS --repo $(RELEASE_REPO) \
	  --verify-tag --draft --prerelease=$$PRERELEASE --title "StackPier $$tag" "$${notes[@]}" --generate-notes
	verify="$$work/verify"
	mkdir "$$verify"
	gh release download "$$tag" --repo $(RELEASE_REPO) --dir "$$verify" \
	  --pattern $(ASSET) --pattern install.sh --pattern SHA256SUMS
	cmp SHA256SUMS "$$verify/SHA256SUMS"
	(cd "$$verify" && sha256sum -c SHA256SUMS)
	gh release edit "$$tag" --repo $(RELEASE_REPO) --draft=false --prerelease=$$PRERELEASE --latest=$$latest


.PHONY: check-no-python-runtime
check-no-python-runtime:
	@bash scripts/check-no-python-runtime.sh
