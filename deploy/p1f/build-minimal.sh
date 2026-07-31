#!/usr/bin/env bash
set -euo pipefail

repo_dir=$(cd "$(dirname "$0")/../.." && pwd)
go_bin=${GO_BIN:-/home/wille/robot/toolchains/go1.25.12/bin/go}
output_dir="$repo_dir/build"
output="$output_dir/picoclaw-p1f-linux-armv7"
evidence_dir="$output_dir/picoclaw-p1f-evidence"
manifest="$output_dir/picoclaw-p1f-build.json"
releases_dir="$output_dir/picoclaw-p1f-releases"
current_link="$output_dir/picoclaw-p1f-current"
work_dir=

cd "$repo_dir"

resolve_current() {
  python3 - "$output_dir" <<'PY'
import json
import os
import pathlib
import sys

output_dir = pathlib.Path(sys.argv[1])
release_root = output_dir / "picoclaw-p1f-releases"
current = output_dir / "picoclaw-p1f-current"
if not current.is_symlink():
    raise SystemExit(f"P1F current pointer is absent or invalid: {current}")
target = os.readlink(current)
if os.path.isabs(target):
    raise SystemExit("P1F current pointer must be relative")
release = (output_dir / target).resolve(strict=True)
release_root_resolved = release_root.resolve(strict=True)
if release.parent != release_root_resolved:
    raise SystemExit(f"P1F current pointer escapes release root: {target}")

paths = {
    "binary": release / "picoclaw-p1f-linux-armv7",
    "evidence": release / "picoclaw-p1f-evidence",
    "manifest": release / "picoclaw-p1f-build.json",
}
if paths["binary"].is_symlink() or not paths["binary"].is_file():
    raise SystemExit("P1F current binary is not a regular file")
if paths["evidence"].is_symlink() or not paths["evidence"].is_dir():
    raise SystemExit("P1F current evidence is not a directory")
if paths["manifest"].is_symlink() or not paths["manifest"].is_file():
    raise SystemExit("P1F current manifest is not a regular file")

print(json.dumps({
    "release": str(release),
    "binary": str(paths["binary"]),
    "evidence": str(paths["evidence"]),
    "manifest": str(paths["manifest"]),
}, sort_keys=True))
PY
}

if (($#)); then
  if [[ $# -eq 1 && $1 == --resolve-current ]]; then
    resolve_current
    exit 0
  fi
  printf 'usage: %s [--resolve-current]\n' "$0" >&2
  exit 64
fi

cleanup() {
  if [[ -n "$work_dir" && "$work_dir" == "$output_dir"/.picoclaw-p1f-build.* ]]; then
    rm -rf -- "$work_dir"
  fi
}
trap cleanup EXIT

is_sensitive_untracked_path() {
  local path=${1,,}
  local name=${path##*/}

  case "$name" in
    .env|.env.*|*secret*|*credential*|*password*|*passwd*|*token*|\
    id_rsa*|id_dsa*|id_ecdsa*|id_ed25519*|authorized_keys|\
    *.key|*.pem|*.pub|*.crt|*.cer|*.csr|*.der|*.p12|*.pfx|\
    *.jks|*.keystore|*.kdbx|*.asc|*.gpg|\
    *.json|*.yaml|*.yml|*.toml|*.ini|*.conf|*.cnf|*.config|*.properties)
      return 0
      ;;
  esac
  return 1
}

is_allowed_untracked_evidence_path() {
  local path=$1

  [[ "$path" =~ ^cmd/picoclaw-p1f/[^/]+\.go$ ]] ||
    [[ "$path" =~ ^internal/p1fws/[^/]+\.go$ ]] ||
    [[ "$path" =~ ^deploy/p1f/test-[A-Za-z0-9._-]+\.sh$ ]] ||
    [[ "$path" =~ ^deploy/p1f/README[A-Za-z0-9._-]*\.md$ ]]
}

collect_untracked_files() {
  untracked_files=()
  mapfile -d '' -t untracked_files < <(
    git ls-files --others --exclude-standard -z | LC_ALL=C sort -z
  )
}

validate_untracked_files() {
  local index
  local path
  local rejected_paths=()
  local rejected_reasons=()

  for path in "${untracked_files[@]}"; do
    if [[ -L "$path" || ! -f "$path" ]]; then
      rejected_paths+=("$path")
      rejected_reasons+=("not a regular in-repository file")
    elif is_sensitive_untracked_path "$path"; then
      rejected_paths+=("$path")
      rejected_reasons+=("sensitive filename or configuration format")
    elif ! is_allowed_untracked_evidence_path "$path"; then
      rejected_paths+=("$path")
      rejected_reasons+=("outside explicit P1F untracked allowlist")
    fi
  done

  if ((${#rejected_paths[@]})); then
    echo "P1F build refused: untracked evidence policy rejected these files:" >&2
    for index in "${!rejected_paths[@]}"; do
      printf '  - %q (%s)\n' \
        "${rejected_paths[$index]}" "${rejected_reasons[$index]}" >&2
    done
    echo "Remove or ignore unexpected files; extend the allowlist only through reviewed P1F build-script changes. Never track secrets to bypass this gate." >&2
    exit 1
  fi
}

write_untracked_archive() {
  local list_file=$1
  local archive_file=$2

  : > "$list_file"
  if ((${#untracked_files[@]})); then
    printf '%s\0' "${untracked_files[@]}" > "$list_file"
    tar --format=gnu --null --files-from="$list_file" \
      --mtime='UTC 1970-01-01' --owner=0 --group=0 --numeric-owner \
      -cf "$archive_file"
  else
    tar --format=gnu --files-from=/dev/null \
      --mtime='UTC 1970-01-01' --owner=0 --group=0 --numeric-owner \
      -cf "$archive_file"
  fi
}

scan_secret_content() {
  local mode=$1
  local source=$2
  local input_path=${3:-}

  python3 /dev/fd/3 "$mode" "$source" "$input_path" 3<<'PY'
import pathlib
import re
import sys
import tarfile

mode, source, input_name = sys.argv[1:]
patterns = (
    (
        "PEM private-key marker",
        re.compile(
            b"-" * 5
            + b"BEGIN "
            + b"(?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?"
            + b"PRIVATE KEY"
            + b"-" * 5
        ),
    ),
    (
        "GitHub fine-grained token",
        re.compile(b"github" + b"_pat_" + rb"[A-Za-z0-9_]{20,}"),
    ),
    (
        "GitHub classic token",
        re.compile(b"gh" + b"p_" + rb"[A-Za-z0-9]{30,}"),
    ),
    (
        "OpenAI API key",
        re.compile(b"s" + b"k-" + rb"[A-Za-z0-9_-]{20,}"),
    ),
    (
        "AWS access key ID",
        re.compile(b"AK" + b"IA" + rb"[0-9A-Z]{16}"),
    ),
    (
        "Slack token",
        re.compile(b"xo" + b"x[A-Za-z]-" + rb"[A-Za-z0-9-]{16,}"),
    ),
)


def scan(data, data_source):
    for credential_type, pattern in patterns:
        match = pattern.search(data)
        if match is None:
            continue
        line = data.count(b"\n", 0, match.start()) + 1
        print(
            "P1F build refused: high-confidence credential content detected",
            file=sys.stderr,
        )
        print(f"  source={data_source}", file=sys.stderr)
        print(f"  credential_type={credential_type}", file=sys.stderr)
        print(f"  line={line}", file=sys.stderr)
        raise SystemExit(1)


if mode == "stdin":
    scan(sys.stdin.buffer.read(), source)
elif mode == "file":
    scan(pathlib.Path(input_name).read_bytes(), source)
elif mode == "tar":
    with tarfile.open(input_name, mode="r:") as archive:
        for member in archive:
            if not member.isfile():
                continue
            extracted = archive.extractfile(member)
            if extracted is None:
                raise RuntimeError(f"cannot read tar member: {member.name}")
            scan(extracted.read(), f"untracked:{member.name}")
else:
    raise RuntimeError(f"unknown secret scan mode: {mode}")
PY
}

scan_current_secret_content() {
  local path

  git diff --binary --full-index HEAD -- |
    scan_secret_content stdin "tracked Git patch"
  for path in "${untracked_files[@]}"; do
    scan_secret_content file "untracked:$path" "$path"
  done
}

capture_git_snapshot() {
  local prefix=$1

  collect_untracked_files
  validate_untracked_files
  git status --porcelain=v1 --untracked-files=all > "$prefix.status"
  git diff --binary --full-index HEAD -- > "$prefix-tracked.patch"
  git rev-parse HEAD > "$prefix.head"
  git branch --show-current > "$prefix.branch"
  write_untracked_archive \
    "$prefix-untracked.list" "$prefix-untracked.tar"
  scan_secret_content file \
    "tracked Git patch snapshot" "$prefix-tracked.patch"
  scan_secret_content tar \
    "allowed untracked archive" "$prefix-untracked.tar"
}

compare_git_snapshots() {
  local before=$1
  local after=$2
  local suffix
  local label

  for suffix in \
    .status -tracked.patch .head .branch -untracked.list -untracked.tar
  do
    label=${suffix#.}
    label=${label#-}
    if ! cmp -s -- "$before$suffix" "$after$suffix"; then
      printf 'P1F build refused: Git evidence changed during build (%s)\n' \
        "$label" >&2
      if [[ "$label" != untracked.tar && "$label" != untracked.list ]]; then
        diff -u -- "$before$suffix" "$after$suffix" >&2 || true
      fi
      return 1
    fi
  done
}

run_host_go() {
  env GOENV=off GOTOOLCHAIN=local GOWORK=off GOFLAGS= \
    "$go_bin" "$@"
}

run_target_go() {
  env GOENV=off GOTOOLCHAIN=local GOWORK=off GOFLAGS= \
    CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 \
    "$go_bin" "$@"
}

capture_go_env() {
  local destination=$1

  run_target_go env -json \
    GOENV GOTOOLCHAIN GOROOT GOVERSION \
    GOOS GOARCH GOARM CGO_ENABLED GOHOSTOS GOHOSTARCH \
    GOPATH GOMOD GOWORK GOMODCACHE GOCACHE GOFLAGS GOEXPERIMENT \
    > "$destination"
}

verify_go_binary() {
  local actual

  actual=$(sha256sum "$go_bin" | awk '{print $1}')
  if [[ "$actual" != "$go_binary_sha" ]]; then
    printf 'P1F build refused: Go executable SHA256 changed during build\n' >&2
    printf 'expected=%s\nactual=%s\n' "$go_binary_sha" "$actual" >&2
    return 1
  fi
}

publish_release() {
  local staged_release=$1
  local release_id=$2

  python3 - \
    "$staged_release" "$releases_dir" "$current_link" "$output_dir" \
    "$output" "$evidence_dir" "$manifest" "$release_id" <<'PY'
import ctypes
import hashlib
import os
import pathlib
import shutil
import signal
import stat
import sys

(
    staged_release_name,
    releases_name,
    current_name,
    output_name,
    binary_name,
    evidence_name,
    manifest_name,
    release_id,
) = sys.argv[1:]

staged_release = pathlib.Path(staged_release_name)
releases = pathlib.Path(releases_name)
current = pathlib.Path(current_name)
output_dir = pathlib.Path(output_name)
compatibility = (
    ("binary", pathlib.Path(binary_name), "picoclaw-p1f-linux-armv7"),
    ("evidence", pathlib.Path(evidence_name), "picoclaw-p1f-evidence"),
    ("manifest", pathlib.Path(manifest_name), "picoclaw-p1f-build.json"),
)

AT_FDCWD = -100
RENAME_EXCHANGE = 2
libc = ctypes.CDLL(None, use_errno=True)
renameat2 = libc.renameat2
renameat2.argtypes = [
    ctypes.c_int,
    ctypes.c_char_p,
    ctypes.c_int,
    ctypes.c_char_p,
    ctypes.c_uint,
]
renameat2.restype = ctypes.c_int


def crash_point(name):
    if os.environ.get("P1F_BUILD_CRASH_AT") != name:
        return
    parent = os.getppid()
    try:
        os.kill(parent, signal.SIGKILL)
    finally:
        os.kill(os.getpid(), signal.SIGKILL)


def exchange(left, right):
    result = renameat2(
        AT_FDCWD,
        os.fsencode(left),
        AT_FDCWD,
        os.fsencode(right),
        RENAME_EXCHANGE,
    )
    if result != 0:
        error = ctypes.get_errno()
        raise OSError(error, os.strerror(error), right)


def fsync_dir(path):
    descriptor = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(descriptor)
    finally:
        os.close(descriptor)


def fsync_tree(root):
    directories = []
    for base, dir_names, file_names in os.walk(root):
        base_path = pathlib.Path(base)
        directories.append(base_path)
        for name in dir_names:
            path = base_path / name
            if path.is_symlink() or not path.is_dir():
                raise RuntimeError(f"release contains invalid directory: {path}")
        for name in file_names:
            path = base_path / name
            mode = path.lstat().st_mode
            if path.is_symlink() or not stat.S_ISREG(mode):
                raise RuntimeError(f"release contains invalid file: {path}")
            descriptor = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
            try:
                os.fsync(descriptor)
            finally:
                os.close(descriptor)
    for path in reversed(directories):
        fsync_dir(path)


def hash_tree(root):
    digest = hashlib.sha256()
    root = pathlib.Path(root)
    for path in sorted(root.rglob("*"), key=lambda item: item.as_posix()):
        relative = path.relative_to(root).as_posix().encode()
        mode = path.lstat().st_mode
        if path.is_symlink():
            raise RuntimeError(f"release contains symlink: {path}")
        if stat.S_ISDIR(mode):
            digest.update(b"D\0" + relative + b"\0")
        elif stat.S_ISREG(mode):
            digest.update(b"F\0" + relative + b"\0")
            with path.open("rb") as source:
                for chunk in iter(lambda: source.read(1024 * 1024), b""):
                    digest.update(chunk)
            digest.update(b"\0")
        else:
            raise RuntimeError(f"release contains special file: {path}")
    return digest.hexdigest()


def validate_release(root):
    root = pathlib.Path(root)
    expected = (
        (root / "picoclaw-p1f-linux-armv7", "file"),
        (root / "picoclaw-p1f-evidence", "dir"),
        (root / "picoclaw-p1f-build.json", "file"),
    )
    for path, kind in expected:
        if path.is_symlink():
            raise RuntimeError(f"release entry is a symlink: {path}")
        if kind == "file" and not path.is_file():
            raise RuntimeError(f"release file is missing: {path}")
        if kind == "dir" and not path.is_dir():
            raise RuntimeError(f"release directory is missing: {path}")
    hash_tree(root)


def remove_path(path):
    path = pathlib.Path(path)
    if not os.path.lexists(path):
        return
    if path.is_dir() and not path.is_symlink():
        shutil.rmtree(path)
    else:
        path.unlink()


def install_version(staged, final, prefix):
    staged = pathlib.Path(staged)
    final = pathlib.Path(final)
    validate_release(staged)
    fsync_tree(staged)
    crash_point(f"{prefix}-after-tree-fsync")
    if final.exists():
        validate_release(final)
        if hash_tree(staged) != hash_tree(final):
            raise RuntimeError(f"release ID collision: {final}")
        remove_path(staged)
    else:
        os.replace(staged, final)
        crash_point(f"{prefix}-after-version-rename")
    fsync_dir(releases)
    crash_point(f"{prefix}-after-releases-fsync")
    return final


def current_release():
    if not os.path.lexists(current):
        return None
    if not current.is_symlink():
        raise RuntimeError(f"current pointer is not a symlink: {current}")
    target = os.readlink(current)
    if os.path.isabs(target):
        raise RuntimeError("current pointer must be relative")
    resolved = (output_dir / target).resolve(strict=True)
    if resolved.parent != releases.resolve(strict=True):
        raise RuntimeError(f"current pointer escapes release root: {target}")
    validate_release(resolved)
    return resolved


def switch_current(release, prefix):
    target = os.path.relpath(release, output_dir)
    temporary = output_dir / f".picoclaw-p1f-current.{os.getpid()}"
    remove_path(temporary)
    os.symlink(target, temporary)
    crash_point(f"{prefix}-after-pointer-temp-create")
    fsync_dir(output_dir)
    crash_point(f"{prefix}-after-pointer-temp-fsync")
    os.replace(temporary, current)
    crash_point(f"{prefix}-after-pointer-rename")
    fsync_dir(output_dir)
    crash_point(f"{prefix}-after-pointer-fsync")


def same_entry(left, right):
    left = pathlib.Path(left)
    right = pathlib.Path(right)
    if left.is_symlink() or right.is_symlink():
        return False
    if left.is_file() and right.is_file():
        return hash_tree(left.parent / left.name) == hash_tree(right.parent / right.name)
    if left.is_dir() and right.is_dir():
        return hash_tree(left) == hash_tree(right)
    return False


def file_digest(path):
    digest = hashlib.sha256()
    with pathlib.Path(path).open("rb") as source:
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def entries_match(left, right):
    left = pathlib.Path(left)
    right = pathlib.Path(right)
    if left.is_symlink() or right.is_symlink():
        return False
    if left.is_file() and right.is_file():
        return file_digest(left) == file_digest(right)
    if left.is_dir() and right.is_dir():
        return hash_tree(left) == hash_tree(right)
    return False


def install_compatibility_link(label, path, release):
    target = f"picoclaw-p1f-current/{path.name}"
    if path.is_symlink():
        if os.readlink(path) != target:
            raise RuntimeError(f"unexpected compatibility symlink: {path}")
        return
    if os.path.lexists(path):
        if release is None or not entries_match(path, release / path.name):
            raise RuntimeError(f"legacy compatibility output is inconsistent: {path}")
    temporary = output_dir / f".picoclaw-p1f-compat.{label}.{os.getpid()}"
    remove_path(temporary)
    os.symlink(target, temporary)
    if os.path.lexists(path):
        exchange(temporary, path)
    else:
        os.replace(temporary, path)
    crash_point(f"compat-{label}-after-rename")
    fsync_dir(output_dir)
    crash_point(f"compat-{label}-after-fsync")
    remove_path(temporary)


output_dir.mkdir(parents=True, exist_ok=True)
releases.mkdir(exist_ok=True)
fsync_dir(output_dir)
crash_point("setup-after-release-root-fsync")

release = current_release()
legacy_types_are_complete = (
    pathlib.Path(binary_name).is_file()
    and not pathlib.Path(binary_name).is_symlink()
    and pathlib.Path(evidence_name).is_dir()
    and not pathlib.Path(evidence_name).is_symlink()
    and pathlib.Path(manifest_name).is_file()
    and not pathlib.Path(manifest_name).is_symlink()
)
legacy_entry_count = sum(
    os.path.lexists(path) and not path.is_symlink()
    for _, path, _ in compatibility
)
if release is None and legacy_entry_count:
    if not legacy_types_are_complete or legacy_entry_count != len(compatibility):
        raise RuntimeError("legacy publication is incomplete; refusing migration")
    legacy_stage = output_dir / f".picoclaw-p1f-legacy.{os.getpid()}"
    remove_path(legacy_stage)
    legacy_stage.mkdir()
    shutil.copy2(binary_name, legacy_stage / pathlib.Path(binary_name).name)
    shutil.copytree(evidence_name, legacy_stage / pathlib.Path(evidence_name).name)
    shutil.copy2(manifest_name, legacy_stage / pathlib.Path(manifest_name).name)
    legacy_id = "legacy-" + hash_tree(legacy_stage)
    release = install_version(legacy_stage, releases / legacy_id, "legacy")
    switch_current(release, "legacy")

new_release = install_version(
    staged_release, releases / release_id, "publish"
)
release = current_release()
for label, path, _ in compatibility:
    install_compatibility_link(label, path, release)
fsync_dir(output_dir)
crash_point("compat-after-all-fsync")
switch_current(new_release, "publish")
PY
}

collect_untracked_files
validate_untracked_files
scan_current_secret_content

printf 'P1F untracked evidence preflight: PASS\n'
printf 'P1F high-confidence secret content preflight: PASS\n'
printf 'approved_untracked_files=%s\n' "${#untracked_files[@]}"
if [[ ${P1F_BUILD_DRY_RUN:-0} == 1 ]]; then
  printf 'P1F build dry-run: no tests, evidence, manifest, or binary written\n'
  exit 0
fi

if [[ ! -x "$go_bin" || ! -f "$go_bin" ]]; then
  printf 'P1F build refused: Go executable is not a regular executable file: %s\n' \
    "$go_bin" >&2
  exit 1
fi
go_bin=$(readlink -f -- "$go_bin")
go_binary_sha=$(sha256sum "$go_bin" | awk '{print $1}')

mkdir -p "$output_dir"
exec 9>"$output_dir/.picoclaw-p1f-build.lock"
if ! flock -n 9; then
  echo "P1F build refused: another minimal build holds the publication lock" >&2
  exit 1
fi

find "$output_dir" -maxdepth 1 -mindepth 1 -type d \
  -name '.picoclaw-p1f-build.*' -exec rm -rf -- {} +
find "$output_dir" -maxdepth 1 -mindepth 1 \
  \( -name '.picoclaw-p1f-current.*' \
  -o -name '.picoclaw-p1f-compat.*' \
  -o -name '.picoclaw-p1f-legacy.*' \) \
  -exec rm -rf -- {} +

work_dir=$(mktemp -d "$output_dir/.picoclaw-p1f-build.XXXXXXXX")
staged_release="$work_dir/release"
staged_evidence="$staged_release/picoclaw-p1f-evidence"
staged_output="$staged_release/picoclaw-p1f-linux-armv7"
staged_manifest="$staged_release/picoclaw-p1f-build.json"
mkdir -p "$staged_evidence"

capture_git_snapshot "$staged_evidence/git-before"

printf '%s  %s\n' "$go_binary_sha" "$go_bin" \
  > "$staged_evidence/go-binary.sha256"
printf '%s\n' \
  'GOENV=off' \
  'GOTOOLCHAIN=local' \
  'GOWORK=off' \
  'GOFLAGS=' \
  'CGO_ENABLED=0' \
  'GOOS=linux' \
  'GOARCH=arm' \
  'GOARM=7' \
  > "$staged_evidence/go-invocation-env.txt"
run_host_go version > "$staged_evidence/go-version.before.txt"
capture_go_env "$staged_evidence/go-env.before.json"

verify_go_binary
run_host_go test -mod=readonly -count=1 -tags p1f_minimal \
  ./cmd/picoclaw-p1f ./internal/p1fws
printf '%s\n' \
  'command=go test -mod=readonly -count=1 -tags p1f_minimal ./cmd/picoclaw-p1f ./internal/p1fws' \
  'status=PASS' \
  > "$staged_evidence/go-test.txt"

run_host_go test -race -mod=readonly -count=1 -tags p1f_minimal \
  ./cmd/picoclaw-p1f ./internal/p1fws
printf '%s\n' \
  'command=go test -race -mod=readonly -count=1 -tags p1f_minimal ./cmd/picoclaw-p1f ./internal/p1fws' \
  'status=PASS' \
  > "$staged_evidence/go-test-race.txt"

run_host_go vet -mod=readonly -tags p1f_minimal \
  ./cmd/picoclaw-p1f ./internal/p1fws
printf '%s\n' \
  'command=go vet -mod=readonly -tags p1f_minimal ./cmd/picoclaw-p1f ./internal/p1fws' \
  'status=PASS' \
  > "$staged_evidence/go-vet.txt"

generic_output="$work_dir/picoclaw-generic-host"
CGO_ENABLED=0 run_host_go build -mod=readonly -tags goolm,stdjson -trimpath \
  -o "$generic_output" ./cmd/picoclaw
generic_sha=$(sha256sum "$generic_output" | awk '{print $1}')
generic_size=$(stat -c %s "$generic_output")
generic_file=$(file -b "$generic_output")
printf '%s\n' \
  'command=CGO_ENABLED=0 go build -mod=readonly -tags goolm,stdjson -trimpath -o <temporary-file> ./cmd/picoclaw' \
  'status=PASS' \
  "artifact_sha256=$generic_sha" \
  "size_bytes=$generic_size" \
  "file=$generic_file" \
  > "$staged_evidence/generic-build.txt"

printf '%s\n' \
  'build_pipeline=PASS' \
  'go_test=PASS' \
  'go_test_race=PASS' \
  'go_vet=PASS' \
  'generic_build=PASS' \
  > "$staged_evidence/test-status.txt"

deps=$(run_target_go list -mod=readonly -tags p1f_minimal \
  -deps ./cmd/picoclaw-p1f)
printf '%s\n' "$deps" > "$staged_evidence/go-deps.txt"
for forbidden in \
  github.com/larksuite/oapi-sdk-go/v3 \
  modernc.org/sqlite \
  github.com/sipeed/picoclaw/pkg/gateway \
  github.com/sipeed/picoclaw/pkg/providers \
  github.com/sipeed/picoclaw/pkg/channels \
  github.com/spf13/cobra
do
  if printf '%s\n' "$deps" | grep -Fqx "$forbidden"; then
    echo "forbidden dependency in P1F minimal build: $forbidden" >&2
    exit 1
  fi
done

build_one() {
  local destination=$1

  verify_go_binary
  run_target_go build -mod=readonly -buildvcs=false \
    -tags p1f_minimal -trimpath -ldflags='-s -w -buildid=' \
    -o "$destination" ./cmd/picoclaw-p1f
}

build_one "$work_dir/build-1"
build_one "$work_dir/build-2"
verify_go_binary

build_1_sha=$(sha256sum "$work_dir/build-1" | awk '{print $1}')
build_2_sha=$(sha256sum "$work_dir/build-2" | awk '{print $1}')
if [[ "$build_1_sha" != "$build_2_sha" ]] ||
  ! cmp -s -- "$work_dir/build-1" "$work_dir/build-2"; then
  printf 'P1F build refused: two ARMv7 builds are not byte-identical\n' >&2
  printf 'build_1_sha256=%s\nbuild_2_sha256=%s\n' \
    "$build_1_sha" "$build_2_sha" >&2
  exit 1
fi
printf 'build_count=2\nbyte_identical=PASS\n' \
  > "$staged_evidence/reproducibility.txt"
printf 'build_1_sha256=%s\nbuild_2_sha256=%s\n' \
  "$build_1_sha" "$build_2_sha" \
  >> "$staged_evidence/reproducibility.txt"

size=$(stat -c %s "$work_dir/build-1")
gzip_size=$(gzip -n -9 -c "$work_dir/build-1" | wc -c)
limit=$((10 * 1024 * 1024))
if ((size > limit)); then
  echo "P1F minimal binary exceeds 10 MiB" >&2
  exit 1
fi
file -b "$work_dir/build-1" > "$staged_evidence/binary-file.txt"

run_host_go version > "$staged_evidence/go-version.after.txt"
capture_go_env "$staged_evidence/go-env.after.json"
verify_go_binary
if ! cmp -s -- \
  "$staged_evidence/go-version.before.txt" \
  "$staged_evidence/go-version.after.txt"; then
  echo "P1F build refused: Go version changed during build" >&2
  exit 1
fi
if ! cmp -s -- \
  "$staged_evidence/go-env.before.json" \
  "$staged_evidence/go-env.after.json"; then
  echo "P1F build refused: Go environment changed during build" >&2
  exit 1
fi

capture_git_snapshot "$staged_evidence/git-after"
compare_git_snapshots \
  "$staged_evidence/git-before" "$staged_evidence/git-after"
printf 'git_snapshot_before_after=PASS\n' \
  > "$staged_evidence/git-snapshot-match.txt"
printf '%s\n' \
  'secret_content_scan=PASS' \
  'scope=tracked-patch,allowed-untracked-archive' \
  > "$staged_evidence/secret-scan.txt"

cp -- "$staged_evidence/git-before.status" \
  "$staged_evidence/git.status"
cp -- "$staged_evidence/git-before-tracked.patch" \
  "$staged_evidence/git-tracked.patch"
cp -- "$staged_evidence/git-before-untracked.list" \
  "$staged_evidence/git-untracked.list"
cp -- "$staged_evidence/git-before-untracked.tar" \
  "$staged_evidence/git-untracked.tar"

branch=$(<"$staged_evidence/git-before.branch")
head_commit=$(<"$staged_evidence/git-before.head")
tree_state=clean
test ! -s "$staged_evidence/git-before.status" || tree_state=dirty
source_state_sha=$(
  {
    printf '%s\n' "$branch" "$head_commit" "$tree_state"
    (
      cd "$staged_evidence"
      sha256sum \
        git.status \
        git-tracked.patch \
        git-untracked.list \
        git-untracked.tar \
        go-deps.txt \
        go-test.txt \
        go-test-race.txt \
        go-vet.txt \
        generic-build.txt \
        test-status.txt \
        go-binary.sha256 \
        go-invocation-env.txt \
        go-env.before.json \
        secret-scan.txt
    )
    sha256sum go.mod go.sum
  } | sha256sum | awk '{print $1}'
)

mv -- "$work_dir/build-1" "$staged_output"
go_version=$(<"$staged_evidence/go-version.before.txt")
go_env_sha=$(sha256sum "$staged_evidence/go-env.before.json" | awk '{print $1}')
release_id="$source_state_sha-$build_1_sha"

python3 - \
  "$staged_manifest" "$staged_evidence" "$repo_dir" \
  "$branch" "$head_commit" "$tree_state" "$source_state_sha" \
  "$go_bin" "$go_binary_sha" "$go_version" "$go_env_sha" \
  "$size" "$gzip_size" "$build_1_sha" "$release_id" <<'PY'
import hashlib
import json
import pathlib
import sys

(
    manifest_name,
    evidence_name,
    repository,
    branch,
    head,
    tree_state,
    source_state_sha256,
    go_binary,
    go_binary_sha256,
    go_version,
    go_env_sha256,
    size_bytes,
    gzip_size_bytes,
    binary_sha256,
    release_id,
) = sys.argv[1:]

evidence_path = pathlib.Path(evidence_name)
go_env = json.loads((evidence_path / "go-env.before.json").read_text())
invocation_env = {}
for line in (evidence_path / "go-invocation-env.txt").read_text().splitlines():
    key, value = line.split("=", 1)
    invocation_env[key] = value
generic_build = {}
for line in (evidence_path / "generic-build.txt").read_text().splitlines():
    key, value = line.split("=", 1)
    generic_build[key] = value
evidence_files = {}
for item in sorted(evidence_path.iterdir(), key=lambda path: path.name):
    if item.is_file():
        evidence_files[item.name] = hashlib.sha256(item.read_bytes()).hexdigest()

manifest = {
    "schema": 2,
    "classification": "p1f-minimal-local-build",
    "publication": {
        "method": "version-directory-current-symlink",
        "release": release_id,
        "release_root": "picoclaw-p1f-releases",
        "current_pointer": "picoclaw-p1f-current",
        "commit_marker": "picoclaw-p1f-current",
        "atomic_resolver": "deploy/p1f/build-minimal.sh --resolve-current",
        "compatibility_paths": [
            "picoclaw-p1f-linux-armv7",
            "picoclaw-p1f-evidence",
            "picoclaw-p1f-build.json",
        ],
    },
    "source": {
        "repository": repository,
        "branch": branch,
        "head": head,
        "tree_state": tree_state,
        "source_state_sha256": source_state_sha256,
        "git_snapshot_before_after_match": True,
        "secret_content_scan": True,
        "git_status_sha256": evidence_files["git.status"],
        "git_tracked_patch_sha256": evidence_files["git-tracked.patch"],
        "git_untracked_list_sha256": evidence_files["git-untracked.list"],
        "git_untracked_tar_sha256": evidence_files["git-untracked.tar"],
    },
    "toolchain": {
        "go_binary": go_binary,
        "go_binary_sha256": go_binary_sha256,
        "go_version": go_version,
        "go_env_sha256": go_env_sha256,
        "go_env": go_env,
        "invocation_env": invocation_env,
    },
    "verification": {
        "go_test": {
            "command": "go test -mod=readonly -count=1 -tags p1f_minimal ./cmd/picoclaw-p1f ./internal/p1fws",
            "status": "PASS",
            "evidence": "go-test.txt",
        },
        "go_test_race": {
            "command": "go test -race -mod=readonly -count=1 -tags p1f_minimal ./cmd/picoclaw-p1f ./internal/p1fws",
            "status": "PASS",
            "evidence": "go-test-race.txt",
        },
        "go_vet": {
            "command": "go vet -mod=readonly -tags p1f_minimal ./cmd/picoclaw-p1f ./internal/p1fws",
            "status": "PASS",
            "evidence": "go-vet.txt",
        },
        "generic_build": {
            "command": "CGO_ENABLED=0 go build -mod=readonly -tags goolm,stdjson -trimpath -o <temporary-file> ./cmd/picoclaw",
            "status": "PASS",
            "evidence": "generic-build.txt",
            "cgo_enabled": False,
            "tags": ["goolm", "stdjson"],
            "artifact_sha256": generic_build["artifact_sha256"],
            "size_bytes": int(generic_build["size_bytes"]),
        },
    },
    "build": {
        "target": "linux/arm/v7",
        "cgo_enabled": False,
        "tags": ["p1f_minimal"],
        "flags": [
            "-mod=readonly",
            "-buildvcs=false",
            "-trimpath",
            "-s",
            "-w",
            "-buildid=",
        ],
        "build_count": 2,
        "byte_identical": True,
        "build_1_sha256": binary_sha256,
        "build_2_sha256": binary_sha256,
    },
    "artifact": {
        "name": "picoclaw-p1f-linux-armv7",
        "size_bytes": int(size_bytes),
        "gzip_size_bytes": int(gzip_size_bytes),
        "sha256": binary_sha256,
    },
    "evidence": {
        "directory": "picoclaw-p1f-evidence",
        "files": evidence_files,
    },
}
pathlib.Path(manifest_name).write_text(
    json.dumps(manifest, ensure_ascii=False, indent=2) + "\n",
    encoding="utf-8",
)
PY

python3 -m json.tool "$staged_manifest" >/dev/null
verify_go_binary
capture_git_snapshot "$work_dir/git-publish-guard"
compare_git_snapshots \
  "$staged_evidence/git-before" "$work_dir/git-publish-guard"

publish_release "$staged_release" "$release_id"

file "$output"
printf '%s  %s\n' "$build_1_sha" "$output"
printf 'size_bytes=%s\n' "$size"
printf 'gzip_size_bytes=%s\n' "$gzip_size"
sha256sum "$manifest" "$evidence_dir"/*
printf 'build_release=%s/%s\n' "$releases_dir" "$release_id"
printf 'build_current=%s\n' "$current_link"
printf 'build_manifest=%s\n' "$manifest"
