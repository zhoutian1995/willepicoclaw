#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd "$(dirname "$0")" && pwd)
build_script="$script_dir/build-minimal.sh"
tmp_dir=$(mktemp -d)
trap 'rm -rf -- "$tmp_dir"' EXIT

pass_count=0
fail_count=0

pass() {
  pass_count=$((pass_count + 1))
  printf 'PASS: %s\n' "$1"
}

fail() {
  fail_count=$((fail_count + 1))
  printf 'FAIL: %s\n%s\n' "$1" "$2" >&2
}

make_fake_go() {
  local destination=$1

  cat > "$destination" <<'SH'
#!/usr/bin/env bash
set -euo pipefail

command_name=${1:-}
shift || true
case "$command_name" in
  version)
    printf 'go version go1.25.12 linux/amd64\n'
    ;;
  env)
    cat <<'JSON'
{
  "CGO_ENABLED": "0",
  "GOARCH": "arm",
  "GOARM": "7",
  "GOCACHE": "/offline/go-cache",
  "GOENV": "off",
  "GOEXPERIMENT": "",
  "GOFLAGS": "",
  "GOHOSTARCH": "amd64",
  "GOHOSTOS": "linux",
  "GOMOD": "/fixture/go.mod",
  "GOMODCACHE": "/offline/go-mod-cache",
  "GOOS": "linux",
  "GOPATH": "/offline/go-path",
  "GOROOT": "/offline/go-root",
  "GOTOOLCHAIN": "local",
  "GOVERSION": "go1.25.12",
  "GOWORK": "off"
}
JSON
    ;;
  test)
    if [[ ${P1F_FAKE_GO_MODE:-success} == fail-test ]] &&
      [[ " $* " != *" -race "* ]]; then
      echo 'injected regular test failure' >&2
      exit 70
    fi
    if [[ ${P1F_FAKE_GO_MODE:-success} == fail-race ]] &&
      [[ " $* " == *" -race "* ]]; then
      echo 'injected race test failure' >&2
      exit 71
    fi
    ;;
  vet)
    if [[ ${P1F_FAKE_GO_MODE:-success} == fail-vet ]]; then
      echo 'injected vet failure' >&2
      exit 72
    fi
    ;;
  list)
    printf 'example.invalid/p1f\n'
    ;;
  build)
    build_args=$*
    label=${P1F_FAKE_GO_LABEL:-NEW}
    output=
    while (($#)); do
      if [[ $1 == -o ]]; then
        output=$2
        shift 2
      else
        shift
      fi
    done
    if [[ ${output##*/} == picoclaw-generic-host ]]; then
      if [[ ${CGO_ENABLED:-} != 0 ]] ||
        [[ " $build_args " != *" -tags goolm,stdjson "* ]]; then
        echo 'generic build did not use the repository static-build tags' >&2
        exit 74
      fi
      if [[ ${P1F_FAKE_GO_MODE:-success} == fail-generic ]]; then
        echo 'injected generic build failure' >&2
        exit 73
      fi
      printf 'P1F_FAKE_GENERIC_BUILD_%s\n' "$label" > "$output"
      exit 0
    fi
    count_file=${P1F_FAKE_GO_COUNT:?}
    count=0
    test ! -f "$count_file" || count=$(<"$count_file")
    count=$((count + 1))
    printf '%s\n' "$count" > "$count_file"
    case ${P1F_FAKE_GO_MODE:-success} in
      fail-second)
        if ((count == 2)); then
          echo 'injected second-build failure' >&2
          exit 73
        fi
        ;;
      mismatch)
        printf 'P1F_FAKE_ARMV7_BUILD_%s_%s\n' "$label" "$count" > "$output"
        exit 0
        ;;
      mutate-tracked)
        if ((count == 1)); then
          printf 'tracked mutation\n' >> cmd/picoclaw-p1f/main.go
        fi
        ;;
      mutate-untracked)
        if ((count == 1)); then
          printf 'package main\n' > cmd/picoclaw-p1f/late.go
        fi
        ;;
      mutate-untracked-content)
        if ((count == 1)); then
          printf '// changed during build\n' \
            >> cmd/picoclaw-p1f/local_test.go
        fi
        ;;
      mutate-untracked-secret)
        if ((count == 1)); then
          printf '%s%s%s\n' '// ' 'AK' 'IAABCDEFGHIJKLMNOP' \
            >> cmd/picoclaw-p1f/local_test.go
        fi
        ;;
      mutate-go)
        if ((count == 1)); then
          printf '# toolchain mutation\n' >> "$0"
        fi
        ;;
    esac
    printf 'P1F_FAKE_ARMV7_BUILD_%s\n' "$label" > "$output"
    ;;
  *)
    printf 'unexpected fake go command: %s\n' "$command_name" >&2
    exit 64
    ;;
esac
SH
  chmod +x "$destination"
}

init_repo() {
  local repo=$1
  local fake_go=$2

  mkdir -p \
    "$repo/deploy/p1f" \
    "$repo/cmd/picoclaw-p1f" \
    "$repo/internal/p1fws" \
    "$(dirname "$fake_go")"
  cp "$build_script" "$repo/deploy/p1f/build-minimal.sh"
  chmod +x "$repo/deploy/p1f/build-minimal.sh"
  printf 'module example.invalid/p1f\n\ngo 1.25\n' > "$repo/go.mod"
  : > "$repo/go.sum"
  printf 'build/\n' > "$repo/.gitignore"
  printf 'package main\n' > "$repo/cmd/picoclaw-p1f/main.go"
  printf 'package p1fws\n' > "$repo/internal/p1fws/client.go"
  make_fake_go "$fake_go"
  (
    cd "$repo"
    git init -q
    git config user.name p1f-atomic-test
    git config user.email p1f-atomic-test.invalid
    git add .
    git commit -qm baseline
  )
}

write_old_publication() {
  local repo=$1

  mkdir -p "$repo/build/picoclaw-p1f-evidence"
  printf 'OLD_BINARY\n' > "$repo/build/picoclaw-p1f-linux-armv7"
  printf 'OLD_MANIFEST\n' > "$repo/build/picoclaw-p1f-build.json"
  printf 'OLD_EVIDENCE\n' > "$repo/build/picoclaw-p1f-evidence/old.txt"
}

publication_sha() {
  local repo=$1

  (
    cd "$repo"
    sha256sum \
      build/picoclaw-p1f-linux-armv7 \
      build/picoclaw-p1f-build.json \
      build/picoclaw-p1f-evidence/old.txt
  )
}

run_build() {
  local repo=$1
  local fake_go=$2
  local mode=$3
  local label=${4:-NEW}
  local crash_at=${5:-}
  local count_file="$(dirname "$repo")/fake-go-count"

  rm -f -- "$count_file"
  (
    cd "$repo"
    GO_BIN="$fake_go" \
      P1F_FAKE_GO_COUNT="$count_file" \
      P1F_FAKE_GO_MODE="$mode" \
      P1F_FAKE_GO_LABEL="$label" \
      P1F_BUILD_CRASH_AT="$crash_at" \
      ./deploy/p1f/build-minimal.sh
  )
}

expect_failure_preserves_old() {
  local label=$1
  local mode=$2
  local expected=$3
  local repo="$tmp_dir/$mode/repo"
  local fake_go="$tmp_dir/$mode/bin/go"
  local before
  local after
  local output

  init_repo "$repo" "$fake_go"
  write_old_publication "$repo"
  if [[ "$mode" == mutate-untracked-content ||
    "$mode" == mutate-untracked-secret ]]; then
    printf 'package main\n' > "$repo/cmd/picoclaw-p1f/local_test.go"
  fi
  before=$(publication_sha "$repo")
  if output=$(run_build "$repo" "$fake_go" "$mode" 2>&1); then
    fail "$label" "unexpected success:\n$output"
    return
  fi
  after=$(publication_sha "$repo")
  if [[ "$before" == "$after" ]] &&
    grep -Fq "$expected" <<<"$output" &&
    ! find "$repo/build" -maxdepth 1 -type d \
      -name '.picoclaw-p1f-build.*' -print -quit | grep -q .; then
    pass "$label"
  else
    fail "$label" "$output"
  fi
}

success_repo="$tmp_dir/success/repo"
success_go="$tmp_dir/success/bin/go"
init_repo "$success_repo" "$success_go"
write_old_publication "$success_repo"
if output=$(run_build "$success_repo" "$success_go" success 2>&1) &&
  [[ $(<"$(dirname "$success_repo")/fake-go-count") == 2 ]] &&
  grep -Fq 'P1F_FAKE_ARMV7_BUILD_NEW' \
    "$success_repo/build/picoclaw-p1f-linux-armv7" &&
  [[ -L "$success_repo/build/picoclaw-p1f-current" ]] &&
  [[ -L "$success_repo/build/picoclaw-p1f-linux-armv7" ]] &&
  [[ -L "$success_repo/build/picoclaw-p1f-evidence" ]] &&
  [[ -L "$success_repo/build/picoclaw-p1f-build.json" ]] &&
  [[ ! -e "$success_repo/build/picoclaw-p1f-evidence/old.txt" ]] &&
  grep -Fq 'git_snapshot_before_after=PASS' \
    "$success_repo/build/picoclaw-p1f-evidence/git-snapshot-match.txt" &&
  grep -Fq 'byte_identical=PASS' \
    "$success_repo/build/picoclaw-p1f-evidence/reproducibility.txt" &&
  python3 - "$success_repo" "$success_go" <<'PY'
import hashlib
import json
import pathlib
import subprocess
import sys

repo = pathlib.Path(sys.argv[1])
go_binary = pathlib.Path(sys.argv[2])
manifest = json.loads(
    (repo / "build/picoclaw-p1f-build.json").read_text(encoding="utf-8")
)
binary = repo / "build/picoclaw-p1f-linux-armv7"
test_status = (
    repo / "build/picoclaw-p1f-evidence/test-status.txt"
).read_text(encoding="utf-8").splitlines()
assert manifest["schema"] == 2
assert manifest["publication"]["method"] == "version-directory-current-symlink"
assert manifest["publication"]["commit_marker"] == "picoclaw-p1f-current"
assert manifest["publication"]["atomic_resolver"].endswith("--resolve-current")
assert manifest["source"]["git_snapshot_before_after_match"] is True
assert manifest["source"]["secret_content_scan"] is True
assert manifest["verification"]["go_test"]["status"] == "PASS"
assert manifest["verification"]["go_test_race"]["status"] == "PASS"
assert manifest["verification"]["go_vet"]["status"] == "PASS"
assert manifest["verification"]["generic_build"]["status"] == "PASS"
assert manifest["verification"]["generic_build"]["cgo_enabled"] is False
assert manifest["verification"]["generic_build"]["tags"] == ["goolm", "stdjson"]
assert manifest["verification"]["generic_build"]["command"].startswith(
    "CGO_ENABLED=0 go build -mod=readonly -tags goolm,stdjson "
)
assert manifest["build"]["build_count"] == 2
assert manifest["build"]["byte_identical"] is True
assert manifest["artifact"]["sha256"] == hashlib.sha256(binary.read_bytes()).hexdigest()
assert manifest["toolchain"]["go_binary_sha256"] == hashlib.sha256(
    go_binary.read_bytes()
).hexdigest()
assert manifest["toolchain"]["go_env"]["GOARCH"] == "arm"
assert manifest["toolchain"]["go_env"]["GOARM"] == "7"
assert manifest["toolchain"]["invocation_env"] == {
    "GOENV": "off",
    "GOTOOLCHAIN": "local",
    "GOWORK": "off",
    "GOFLAGS": "",
    "CGO_ENABLED": "0",
    "GOOS": "linux",
    "GOARCH": "arm",
    "GOARM": "7",
}
assert test_status == [
    "build_pipeline=PASS",
    "go_test=PASS",
    "go_test_race=PASS",
    "go_vet=PASS",
    "generic_build=PASS",
]
resolved = json.loads(subprocess.check_output(
    [repo / "deploy/p1f/build-minimal.sh", "--resolve-current"],
    cwd=repo,
    text=True,
))
release = pathlib.Path(resolved["release"])
assert release.parent == repo / "build/picoclaw-p1f-releases"
assert pathlib.Path(resolved["binary"]) == release / "picoclaw-p1f-linux-armv7"
assert pathlib.Path(resolved["evidence"]) == release / "picoclaw-p1f-evidence"
assert pathlib.Path(resolved["manifest"]) == release / "picoclaw-p1f-build.json"
PY
then
  pass "successful build publishes one complete version through one pointer"
else
  fail "successful atomic publication" "$output"
fi

expect_failure_preserves_old \
  "regular Go test failure preserves the old publication" \
  fail-test \
  "injected regular test failure"
expect_failure_preserves_old \
  "race test failure preserves the old publication" \
  fail-race \
  "injected race test failure"
expect_failure_preserves_old \
  "Go vet failure preserves the old publication" \
  fail-vet \
  "injected vet failure"
expect_failure_preserves_old \
  "generic build failure preserves the old publication" \
  fail-generic \
  "injected generic build failure"
expect_failure_preserves_old \
  "second ARMv7 build failure preserves the old publication" \
  fail-second \
  "injected second-build failure"
expect_failure_preserves_old \
  "non-identical ARMv7 builds preserve the old publication" \
  mismatch \
  "two ARMv7 builds are not byte-identical"
expect_failure_preserves_old \
  "tracked source TOCTOU preserves the old publication" \
  mutate-tracked \
  "Git evidence changed during build"
expect_failure_preserves_old \
  "untracked allowlist TOCTOU preserves the old publication" \
  mutate-untracked \
  "Git evidence changed during build"
expect_failure_preserves_old \
  "untracked content TOCTOU is detected by archive bytes" \
  mutate-untracked-content \
  "Git evidence changed during build (untracked.tar)"
expect_failure_preserves_old \
  "secret introduced during build preserves the old publication" \
  mutate-untracked-secret \
  "high-confidence credential content detected"
expect_failure_preserves_old \
  "Go executable TOCTOU preserves the old publication" \
  mutate-go \
  "Go executable SHA256 changed during build"

publication_state() {
  local repo=$1

  python3 - "$repo" <<'PY'
import hashlib
import json
import os
import pathlib
import sys

repo = pathlib.Path(sys.argv[1])
build = repo / "build"


def classify(binary, evidence, manifest):
    binary_bytes = binary.read_bytes()
    manifest_bytes = manifest.read_bytes()
    if binary_bytes == b"OLD_BINARY\n":
        assert manifest_bytes == b"OLD_MANIFEST\n"
        assert (evidence / "old.txt").read_bytes() == b"OLD_EVIDENCE\n"
        return "OLD"
    prefix = b"P1F_FAKE_ARMV7_BUILD_"
    assert binary_bytes.startswith(prefix) and binary_bytes.endswith(b"\n")
    label = binary_bytes[len(prefix):-1].decode("ascii")
    document = json.loads(manifest_bytes)
    assert document["publication"]["commit_marker"] == "picoclaw-p1f-current"
    assert document["artifact"]["sha256"] == hashlib.sha256(binary_bytes).hexdigest()
    assert (evidence / "git-snapshot-match.txt").read_text().strip() == (
        "git_snapshot_before_after=PASS"
    )
    return label


compatibility_state = classify(
    build / "picoclaw-p1f-linux-armv7",
    build / "picoclaw-p1f-evidence",
    build / "picoclaw-p1f-build.json",
)
current = build / "picoclaw-p1f-current"
if current.is_symlink():
    target = os.readlink(current)
    assert not os.path.isabs(target)
    release = (build / target).resolve(strict=True)
    assert release.parent == (build / "picoclaw-p1f-releases").resolve(strict=True)
    current_state = classify(
        release / "picoclaw-p1f-linux-armv7",
        release / "picoclaw-p1f-evidence",
        release / "picoclaw-p1f-build.json",
    )
    assert current_state == compatibility_state
elif os.path.lexists(current):
    raise AssertionError("current pointer is not a symlink")
else:
    assert compatibility_state == "OLD"
print(compatibility_state)
PY
}

temporary_publication_state_absent() {
  local repo=$1

  ! find "$repo/build" -maxdepth 1 -mindepth 1 \
    \( \( -type d -name '.picoclaw-p1f-build.*' \) \
    -o -name '.picoclaw-p1f-current.*' \
    -o -name '.picoclaw-p1f-compat.*' \
    -o -name '.picoclaw-p1f-legacy.*' \) \
    -print -quit | grep -q .
}

expect_crash_recovery() {
  local phase=$1
  local crash_at=$2
  local repo="$tmp_dir/crash-$phase-$crash_at/repo"
  local fake_go="$tmp_dir/crash-$phase-$crash_at/bin/go"
  local before_state
  local after_state
  local final_state
  local output
  local label

  init_repo "$repo" "$fake_go"
  write_old_publication "$repo"
  label=V1
  if [[ "$phase" == upgrade ]]; then
    if ! output=$(run_build "$repo" "$fake_go" success V1 2>&1); then
      fail "$phase crash at $crash_at" "V1 setup failed:\n$output"
      return
    fi
    label=V2
  fi
  before_state=$(publication_state "$repo")
  if output=$(run_build "$repo" "$fake_go" success "$label" "$crash_at" 2>&1); then
    fail "$phase crash at $crash_at" "crash point was not reached:\n$output"
    return
  fi
  if ! after_state=$(publication_state "$repo"); then
    fail "$phase crash at $crash_at" "publication is incomplete after SIGKILL"
    return
  fi
  if [[ "$after_state" != "$before_state" && "$after_state" != "$label" ]]; then
    fail "$phase crash at $crash_at" \
      "unexpected visible state: before=$before_state after=$after_state"
    return
  fi
  if ! output=$(run_build "$repo" "$fake_go" success "$label" 2>&1); then
    fail "$phase recovery at $crash_at" "$output"
    return
  fi
  final_state=$(publication_state "$repo")
  if [[ "$final_state" == "$label" ]] &&
    [[ -L "$repo/build/picoclaw-p1f-linux-armv7" ]] &&
    [[ -L "$repo/build/picoclaw-p1f-evidence" ]] &&
    [[ -L "$repo/build/picoclaw-p1f-build.json" ]] &&
    temporary_publication_state_absent "$repo"; then
    pass "$phase SIGKILL at $crash_at leaves old/new complete and recovers"
  else
    fail "$phase recovery at $crash_at" \
      "final_state=$final_state; temporary state or compatibility links remain"
  fi
}

for crash_at in \
  setup-after-release-root-fsync \
  legacy-after-tree-fsync \
  legacy-after-version-rename \
  legacy-after-releases-fsync \
  legacy-after-pointer-temp-create \
  legacy-after-pointer-temp-fsync \
  legacy-after-pointer-rename \
  legacy-after-pointer-fsync \
  compat-binary-after-rename \
  compat-binary-after-fsync \
  compat-evidence-after-rename \
  compat-evidence-after-fsync \
  compat-manifest-after-rename \
  compat-manifest-after-fsync \
  compat-after-all-fsync
do
  expect_crash_recovery migration "$crash_at"
done

for crash_at in \
  publish-after-tree-fsync \
  publish-after-version-rename \
  publish-after-releases-fsync \
  compat-after-all-fsync \
  publish-after-pointer-temp-create \
  publish-after-pointer-temp-fsync \
  publish-after-pointer-rename \
  publish-after-pointer-fsync
do
  expect_crash_recovery upgrade "$crash_at"
done

printf 'P1F_BUILD_ATOMIC_TESTS_PASS=%s\n' "$pass_count"
printf 'P1F_BUILD_ATOMIC_TESTS_FAIL=%s\n' "$fail_count"
test "$fail_count" -eq 0
