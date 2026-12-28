#!/usr/bin/env bash
# Runs "dcraft check" for a pull request. action.yml says what the variables mean.
set -euo pipefail

mark='<!-- dcraft-check -->'
work=$(mktemp -d)
box=
clean() {
  rm -rf "$work"
  if [ -n "$box" ]; then docker rm "$box" >/dev/null; fi
}
trap clean EXIT

stop() {
  echo "::error title=DCraft check::$1"
  echo "result=failed" >>"$GITHUB_OUTPUT"
  exit 1
}

# A check that could not run must not look like one that passed.
if [ -z "${DCRAFT_PASSWORD:-}" ] || [ -z "${DCRAFT_URL:-}" ] || [ -z "${DCRAFT_USER:-}" ]; then
  stop "The address, the user or the password is empty. GitHub gives no secrets to pull requests from forks: check those by hand."
fi
[ -d "$FOLDER" ] || stop "There is no folder $FOLDER. Is actions/checkout before this step?"

if [ -n "${TOOL:-}" ]; then
  tool=$TOOL
elif [ -n "${IMAGE:-}" ]; then
  box=$(docker create "$IMAGE") || stop "The image $IMAGE cannot be loaded. Sign in to its registry in a step before."
  tool=$work/dcraft
  docker cp "$box:/usr/local/bin/dcraft" "$tool" >/dev/null || stop "The image $IMAGE has no tool dcraft. It needs version 2.0.0 or newer."
else
  stop "Enter image or tool."
fi

options=(--markdown)
if [ "${STRICT:-}" = true ]; then options+=(--strict); fi
result=passed
# The tool does not need the token of GitHub.
env -u GH_TOKEN "$tool" check "$FOLDER" "${options[@]}" >"$work/out" 2>"$work/err" || result=failed

{
  echo "$mark"
  cat "$work/out"
  if [ "$result" = failed ]; then
    printf '\n**The check failed.** What the tool said:\n\n'
    sed 's/^/    /' "$work/err"
  fi
} >"$work/body"
cat "$work/body" >>"$GITHUB_STEP_SUMMARY"
echo "result=$result" >>"$GITHUB_OUTPUT"
cat "$work/out" "$work/err"

if [ "${COMMENT:-}" = true ] && [ -n "${PULL_REQUEST:-}" ]; then
  # A comment holds at most 65,536 characters. The whole result is in the summary of the run.
  if [ "$(wc -c <"$work/body")" -gt 60000 ]; then
    head -c 60000 "$work/body" | iconv -f UTF-8 -t UTF-8 -c >"$work/short" || true
    printf '\n\n… The rest is in the summary of the run.\n' >>"$work/short"
    mv "$work/short" "$work/body"
  fi
  comments="repos/$GITHUB_REPOSITORY/issues/$PULL_REQUEST/comments"
  if old=$(gh api --paginate "$comments" --jq ".[] | select(.user.type == \"Bot\" and (.body | startswith(\"$mark\"))) | .id") &&
    if [ -n "$old" ]; then
      gh api --silent --method PATCH "repos/$GITHUB_REPOSITORY/issues/comments/$(head -n 1 <<<"$old")" -F "body=@$work/body"
    else
      gh api --silent --method POST "$comments" -F "body=@$work/body"
    fi; then :; else
    echo "::warning title=DCraft check::The comment could not be written. The job needs the permission pull-requests: write. The result is in the summary of the run."
  fi
fi

if [ "$result" = failed ]; then
  echo "::error title=DCraft check::This change cannot be applied as it is. The summary of the run says why."
  exit 1
fi
