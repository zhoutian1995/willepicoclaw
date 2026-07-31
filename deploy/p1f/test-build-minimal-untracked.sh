#!/usr/bin/env bash
set -euo pipefail

script_dir=$(cd "$(dirname "$0")" && pwd)
build_script="$script_dir/build-minimal.sh"
tmp_dir=$(mktemp -d)
trap 'rm -rf -- "$tmp_dir"' EXIT

pass_count=0
fail_count=0

init_repo() {
  local repo=$1

  mkdir -p "$repo/deploy/p1f"
  cp "$build_script" "$repo/deploy/p1f/build-minimal.sh"
  chmod +x "$repo/deploy/p1f/build-minimal.sh"
  (
    cd "$repo"
    git init -q
    git config user.name p1f-policy-test
    git config user.email p1f-policy-test.invalid
    git add deploy/p1f/build-minimal.sh
    git commit -qm baseline
  )
}

run_dry_run() {
  local repo=$1
  (
    cd "$repo"
    P1F_BUILD_DRY_RUN=1 ./deploy/p1f/build-minimal.sh
  )
}

pass() {
  pass_count=$((pass_count + 1))
  printf 'PASS: %s\n' "$1"
}

fail() {
  fail_count=$((fail_count + 1))
  printf 'FAIL: %s\n%s\n' "$1" "$2" >&2
}

allowed_repo="$tmp_dir/allowed"
init_repo "$allowed_repo"
mkdir -p \
  "$allowed_repo/cmd/picoclaw-p1f" \
  "$allowed_repo/internal/p1fws"
printf 'package main\n' > "$allowed_repo/cmd/picoclaw-p1f/extra.go"
printf 'package p1fws\n' > "$allowed_repo/internal/p1fws/client_test.go"
printf '#!/usr/bin/env bash\nexit 0\n' > "$allowed_repo/deploy/p1f/test-fixture.sh"
printf '# P1F fixture\n' > "$allowed_repo/deploy/p1f/README.fixture.md"
if output=$(run_dry_run "$allowed_repo" 2>&1) &&
  grep -Fq 'P1F untracked evidence preflight: PASS' <<<"$output" &&
  grep -Fq 'approved_untracked_files=4' <<<"$output"; then
  pass "explicit P1F source, test, script, and README paths are allowed"
else
  fail "explicit allowlist" "$output"
fi

expect_rejected() {
  local label=$1
  local relative_path=$2
  local expected_reason=$3
  local repo="$tmp_dir/$label"
  local output

  init_repo "$repo"
  mkdir -p "$(dirname "$repo/$relative_path")"
  printf 'fixture\n' > "$repo/$relative_path"
  if output=$(run_dry_run "$repo" 2>&1); then
    fail "$label" "unexpected success:\n$output"
  elif grep -Fq "$relative_path" <<<"$output" &&
    grep -Fq "$expected_reason" <<<"$output"; then
    pass "$label"
  else
    fail "$label" "$output"
  fi
}

expect_rejected \
  "private key is rejected" \
  "deploy/p1f/device-private.key" \
  "sensitive filename or configuration format"
expect_rejected \
  "untracked config is rejected" \
  "internal/p1fws/config.local.json" \
  "sensitive filename or configuration format"
expect_rejected \
  "non-P1F source is rejected" \
  "internal/other/helper.go" \
  "outside explicit P1F untracked allowlist"

write_secret_fixture() {
  local credential_type=$1
  local destination=$2

  case "$credential_type" in
    pem-private)
      printf '%s%s%s\n' '// ' '-----BEGIN ' 'PRIVATE KEY-----' \
        >> "$destination"
      ;;
    github-fine)
      printf '%s%s%s\n' '// ' 'github' \
        '_pat_ABCDEFGHIJKLMNOPQRSTUVWXYZ012345' >> "$destination"
      ;;
    github-classic)
      printf '%s%s%s\n' '// ' 'gh' \
        'p_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789' >> "$destination"
      ;;
    openai)
      printf '%s%s%s\n' '// ' 's' \
        'k-ABCDEFGHIJKLMNOPQRSTUVWXYZ012345' >> "$destination"
      ;;
    aws)
      printf '%s%s%s\n' '// ' 'AK' 'IAABCDEFGHIJKLMNOP' \
        >> "$destination"
      ;;
    slack)
      printf '%s%s%s\n' '// ' 'xo' \
        'xb-ABCDEFGHIJKLMNOPQRSTUVWXYZ012345' >> "$destination"
      ;;
    *)
      printf 'unknown fixture credential type: %s\n' \
        "$credential_type" >&2
      return 1
      ;;
  esac
}

write_negative_fixtures() {
  local destination=$1

  printf '%s%s%s\n' '// ' '-----BEGIN ' 'PUBLIC KEY-----' \
    >> "$destination"
  printf '%s%s%s\n' '// ' 'github' '_pat_short' >> "$destination"
  printf '%s%s%s\n' '// ' 'gh' 'p_short' >> "$destination"
  printf '%s%s%s\n' '// ' 's' 'k-short' >> "$destination"
  printf '%s%s%s\n' '// ' 'AK' 'IA1234' >> "$destination"
  printf '%s%s%s\n' '// ' 'xo' 'xb-short' >> "$destination"
}

expect_content_secret_rejected() {
  local label=$1
  local scope=$2
  local fixture_type=$3
  local expected_type=$4
  local repo="$tmp_dir/content-$fixture_type-$scope"
  local relative_path
  local output

  init_repo "$repo"
  if [[ "$scope" == tracked ]]; then
    relative_path="cmd/picoclaw-p1f/content_fixture.go"
    mkdir -p "$repo/$(dirname "$relative_path")"
    printf 'package main\n' > "$repo/$relative_path"
    (
      cd "$repo"
      git add "$relative_path"
      git commit -qm content-baseline
    )
  else
    relative_path="internal/p1fws/content_fixture_test.go"
    mkdir -p "$repo/$(dirname "$relative_path")"
    printf 'package p1fws\n' > "$repo/$relative_path"
  fi
  write_secret_fixture "$fixture_type" "$repo/$relative_path"

  if output=$(run_dry_run "$repo" 2>&1); then
    fail "$label" "unexpected success:\n$output"
  elif grep -Fq 'high-confidence credential content detected' <<<"$output" &&
    grep -Fq "credential_type=$expected_type" <<<"$output"; then
    pass "$label"
  else
    fail "$label" "$output"
  fi
}

expect_content_lookalikes_allowed() {
  local label=$1
  local scope=$2
  local repo="$tmp_dir/content-negative-$scope"
  local relative_path
  local output

  init_repo "$repo"
  if [[ "$scope" == tracked ]]; then
    relative_path="cmd/picoclaw-p1f/content_fixture.go"
    mkdir -p "$repo/$(dirname "$relative_path")"
    printf 'package main\n' > "$repo/$relative_path"
    (
      cd "$repo"
      git add "$relative_path"
      git commit -qm content-baseline
    )
  else
    relative_path="internal/p1fws/content_fixture_test.go"
    mkdir -p "$repo/$(dirname "$relative_path")"
    printf 'package p1fws\n' > "$repo/$relative_path"
  fi
  write_negative_fixtures "$repo/$relative_path"

  if output=$(run_dry_run "$repo" 2>&1) &&
    grep -Fq 'P1F high-confidence secret content preflight: PASS' \
      <<<"$output"; then
    pass "$label"
  else
    fail "$label" "$output"
  fi
}

expect_content_secret_rejected \
  "tracked PEM private-key marker is rejected" \
  tracked pem-private "PEM private-key marker"
expect_content_secret_rejected \
  "untracked GitHub fine-grained token is rejected" \
  untracked github-fine "GitHub fine-grained token"
expect_content_secret_rejected \
  "tracked GitHub classic token is rejected" \
  tracked github-classic "GitHub classic token"
expect_content_secret_rejected \
  "untracked OpenAI API key is rejected" \
  untracked openai "OpenAI API key"
expect_content_secret_rejected \
  "tracked AWS access key ID is rejected" \
  tracked aws "AWS access key ID"
expect_content_secret_rejected \
  "untracked Slack token is rejected" \
  untracked slack "Slack token"
expect_content_lookalikes_allowed \
  "tracked short lookalikes and public-key marker are allowed" tracked
expect_content_lookalikes_allowed \
  "untracked short lookalikes and public-key marker are allowed" untracked

symlink_repo="$tmp_dir/symlink"
init_repo "$symlink_repo"
mkdir -p "$symlink_repo/internal/p1fws"
ln -s /etc/hosts "$symlink_repo/internal/p1fws/linked.go"
if output=$(run_dry_run "$symlink_repo" 2>&1); then
  fail "allowed-name symlink is rejected" "unexpected success:\n$output"
elif grep -Fq 'internal/p1fws/linked.go' <<<"$output" &&
  grep -Fq 'not a regular in-repository file' <<<"$output"; then
  pass "allowed-name symlink is rejected"
else
  fail "allowed-name symlink is rejected" "$output"
fi

printf 'P1F_BUILD_POLICY_TESTS_PASS=%s\n' "$pass_count"
printf 'P1F_BUILD_POLICY_TESTS_FAIL=%s\n' "$fail_count"
test "$fail_count" -eq 0
