#!/usr/bin/env bash
# The team's documented flake protocol, codified: one re-run before red.
# A deterministic failure fails both attempts; a timing flake passes the
# second. CI runners (2 shared cores) trip the timing-sensitive pins
# ~40% of the time — see decisions.log #50/#56.
#
# F6/C3: the retry must not hide the flake. BOTH attempts land in a log
# file, the warning names it, and the job summary records every suite
# that needed the retry — so "the suite leaned on the retry" is visible
# instead of being buried behind a green build.
set -u
cmd=("$@")
base=$(basename -- "${cmd[0]}")
case "$base" in
  node)
    tag="node"
    for ((i = 1; i < ${#cmd[@]}; i++)); do
      case "${cmd[i]}" in
        -*) continue ;;
        *) tag=$(basename -- "${cmd[i]}"); break ;;
      esac
    done
    ;;
  go)
    sub="${cmd[1]:-go}"
    tag="go-$sub"
    for ((i = 2; i < ${#cmd[@]}; i++)); do
      case "${cmd[i]}" in
        -race) tag="${tag}-race" ;;
        -tags)
          if [ $((i + 1)) -lt ${#cmd[@]} ]; then
            tag="${tag}-${cmd[i+1]}"
            i=$((i + 1))
          fi
          ;;
        -tags=*) tag="${tag}-${cmd[i]#-tags=}" ;;
      esac
    done
    ;;
  *)
    tag="$base"
    ;;
esac
tag="${tag//[^A-Za-z0-9._-]/_}"
[ -z "$tag" ] && tag="cmd"

logdir="${RUNNER_TEMP:-${TMPDIR:-/tmp}}"
log="$logdir/wp-retry-$tag-$$.log"

write_summary_row() {
  [ -n "${GITHUB_STEP_SUMMARY:-}" ] || return 0
  if [ ! -s "$GITHUB_STEP_SUMMARY" ] || ! grep -qF '| suite | outcome | log |' "$GITHUB_STEP_SUMMARY"; then
    {
      echo '| suite | outcome | log |'
      echo '| --- | --- | --- |'
    } >> "$GITHUB_STEP_SUMMARY"
  fi
  echo "| $1 | $2 | $3 |" >> "$GITHUB_STEP_SUMMARY"
}

"${cmd[@]}" 2>&1 | tee "$log"
rc=${PIPESTATUS[0]}
if [ $rc -eq 0 ]; then
  rm -f "$log" # a clean first attempt needs no evidence
  exit 0
fi
echo "::warning::$tag first attempt failed (exit $rc) — single re-run per the flake protocol (log: $log)"
write_summary_row "$tag" "attempt 1 failed (exit $rc)" "$log"
sleep 2
"${cmd[@]}" 2>&1 | tee -a "$log"
rc=${PIPESTATUS[0]}
if [ $rc -eq 0 ]; then
  echo "::warning::$tag passed only after the retry — the flake log is at $log"
  write_summary_row "$tag" "PASSED on retry" "$log"
  exit 0
fi
echo "::error::$tag failed twice (exit $rc) — the log is at $log"
write_summary_row "$tag" "attempt 2 failed (exit $rc)" "$log"
exit $rc
