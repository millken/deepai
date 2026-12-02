#!/usr/bin/env bash
# macOS Bash 3.2+ compatible; noglob prevents focus notes like pkg/* from expanding.
set -fuo pipefail

RAW_ARGS="${SKILL_ARGS:-$*}"

PR_TARGET=""
FORCE_FAST=0
FORCE_DEEP=0
FORCE_REREVIEW=0
FORCE_INITIAL=0
ALLOW_POST=0
FOCUS_NOTES=""

TOKENS=()
if [ -n "$RAW_ARGS" ]; then
  read -r -a TOKENS <<< "$RAW_ARGS"
fi

for tok in "${TOKENS[@]+"${TOKENS[@]}"}"; do
  case "$tok" in
    --fast) FORCE_FAST=1 ;;
    --deep) FORCE_DEEP=1 ;;
    --rereview|rereview|re-review|复审|再审) FORCE_REREVIEW=1 ;;
    --initial|initial|初审) FORCE_INITIAL=1 ;;
    --comment|--post) ALLOW_POST=1 ;;
    https://github.com/*/pull/*|*..*)
      if [ -z "$PR_TARGET" ]; then
        PR_TARGET="$tok"
      else
        FOCUS_NOTES="${FOCUS_NOTES:+$FOCUS_NOTES }$tok"
      fi
      ;;
    \#*[0-9]*|[0-9]*)
      cleaned=$(printf '%s' "$tok" | sed -E 's/^#?([0-9]+)(待评审|评审|复审|再审|终审)?$/\1/')
      if printf '%s' "$cleaned" | grep -Eq '^[0-9]+$'; then
        if [ -z "$PR_TARGET" ]; then
          PR_TARGET="$cleaned"
        fi
        case "$tok" in
          *复审*|*再审*) FORCE_REREVIEW=1 ;;
        esac
      else
        FOCUS_NOTES="${FOCUS_NOTES:+$FOCUS_NOTES }$tok"
      fi
      ;;
    待评审|评审|review) ;;
    *)
      FOCUS_NOTES="${FOCUS_NOTES:+$FOCUS_NOTES }$tok"
      ;;
  esac
done

REPO_ROOT=$(git rev-parse --show-toplevel 2>/dev/null || pwd)
REPO_KEY=$(printf '%s' "$REPO_ROOT" | cksum | awk '{print $1}')
BASE_TMP="${TMPDIR:-/tmp}/deepai-code-review/repo-${REPO_KEY}"
mkdir -p "$BASE_TMP"

SOURCE_MODE="gh"
PR_NUM=""
PR_STATE="OPEN"
IS_DRAFT="false"
BASE_REF=""
BASE_SHA=""
HEAD_REF=""
HEAD_SHA=""
PR_URL=""
PR_TITLE=""

META_RAW="${BASE_TMP}/probe_pr_raw.$$"
trap 'rm -f "$META_RAW"' EXIT

# Single gh pr view call emits TSV metadata on line 1 and summary markdown from line 2.
GH_JQ='([.number, .state, .isDraft, .baseRefName, .baseRefOid, .headRefName, .headRefOid, .url, (.title | gsub("[\t\r\n]"; " "))] | @tsv) + "\n# PR #\(.number): \(.title)\n- URL: \(.url)\n- Author: \(.author.login // "unknown")\n- State: \(.state) (draft=\(.isDraft))\n- Branches: \(.headRefName) -> \(.baseRefName)\n\n## Description\n\(.body // "(empty)")\n\n## Recent PR Comments\n" + (if (.comments | length) == 0 then "(none)\n" else (.comments[-8:] | map("- **@\(.author.login // "user")** (\(.createdAt)): \(.body | gsub("\r"; ""))") | join("\n\n")) end) + "\n\n## Recent Reviews\n" + (if (.reviews | length) == 0 then "(none)\n" else (.reviews[-8:] | map("- **@\(.author.login // "user")** [\(.state)]: \(.body // "" | gsub("\r"; ""))") | join("\n\n")) end)'

if command -v gh >/dev/null 2>&1 && ! printf '%s' "$PR_TARGET" | grep -Eq '\.\.'; then
  if [ -n "$PR_TARGET" ]; then
    gh pr view "$PR_TARGET" \
      --json number,state,isDraft,baseRefName,baseRefOid,headRefName,headRefOid,url,title,author,body,comments,reviews \
      --jq "$GH_JQ" > "$META_RAW" 2>/dev/null || SOURCE_MODE="git"
  else
    gh pr view \
      --json number,state,isDraft,baseRefName,baseRefOid,headRefName,headRefOid,url,title,author,body,comments,reviews \
      --jq "$GH_JQ" > "$META_RAW" 2>/dev/null || SOURCE_MODE="git"
  fi
else
  SOURCE_MODE="git"
fi

reset_dossier() {
  local dir="$1"
  mkdir -p "$dir"
  rm -rf \
    "$dir/patches" \
    "$dir/manifest_raw.tsv" \
    "$dir/manifest.tsv" \
    "$dir/deleted_guards.md" \
    "$dir/skipped_generated.md" \
    "$dir/stats.tsv" \
    "$dir/incremental.patch" \
    "$dir/checks.txt" \
    "$dir/full.patch" \
    "$dir/diff.err"
  mkdir -p "$dir/patches"
}

if [ "$SOURCE_MODE" = "gh" ] && [ -s "$META_RAW" ]; then
  IFS=$'\t' read -r PR_NUM PR_STATE IS_DRAFT BASE_REF BASE_SHA HEAD_REF HEAD_SHA PR_URL PR_TITLE < "$META_RAW"
  OUT_DIR="${BASE_TMP}/pr-${PR_NUM}"
  reset_dossier "$OUT_DIR"
  tail -n +2 "$META_RAW" > "$OUT_DIR/meta_summary.md"

  gh pr diff "$PR_NUM" > "$OUT_DIR/full.patch" 2>"$OUT_DIR/diff.err" &
  PID_DIFF=$!

  gh pr checks "$PR_NUM" > "$OUT_DIR/checks.txt" 2>&1 &
  PID_CHECKS=$!

  wait "$PID_DIFF" || true
  wait "$PID_CHECKS" || true

  if [ -n "$HEAD_SHA" ] && ! git cat-file -e "${HEAD_SHA}^{commit}" 2>/dev/null; then
    git fetch --quiet origin "pull/${PR_NUM}/head" 2>/dev/null || true
  fi
else
  SOURCE_MODE="git"
  RANGE="$PR_TARGET"
  if [ -z "$RANGE" ]; then
    DEFAULT_BASE=$(git symbolic-ref refs/remotes/origin/HEAD 2>/dev/null | sed 's@^refs/remotes/@@' || true)
    if [ -z "$DEFAULT_BASE" ]; then
      for cand in origin/main origin/master main master; do
        if git rev-parse --verify "$cand" >/dev/null 2>&1; then
          DEFAULT_BASE="$cand"
          break
        fi
      done
    fi
    if [ -n "$DEFAULT_BASE" ]; then
      MERGE_BASE=$(git merge-base "$DEFAULT_BASE" HEAD 2>/dev/null || echo "$DEFAULT_BASE")
      RANGE="${MERGE_BASE}..HEAD"
      BASE_REF="$DEFAULT_BASE"
      BASE_SHA="$MERGE_BASE"
    else
      RANGE="HEAD"
      BASE_REF="HEAD"
    fi
  fi
  HEAD_REF=$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "HEAD")
  HEAD_SHA=$(git rev-parse HEAD 2>/dev/null || echo "")
  SLUG=$(printf '%s' "${RANGE}-${HEAD_REF}" | tr '/: .' '____')
  OUT_DIR="${BASE_TMP}/local-${SLUG}"
  reset_dossier "$OUT_DIR"

  PR_NUM="local (${RANGE})"
  PR_TITLE="Local branch changes (${HEAD_REF}: ${RANGE})"
  {
    echo "# Local Review: ${PR_TITLE}"
    echo "- Head SHA: ${HEAD_SHA}"
    echo ""
    echo "## Recent Commits"
    git log --oneline -n 10 "$RANGE" 2>/dev/null || true
  } > "$OUT_DIR/meta_summary.md"

  # --no-ext-diff bypasses user-configured external diff drivers so awk parses standard unified diffs.
  if [ "$RANGE" = "HEAD" ]; then
    git diff --no-ext-diff -U5 HEAD > "$OUT_DIR/full.patch" 2>"$OUT_DIR/diff.err" || true
  else
    git diff --no-ext-diff -U5 "$RANGE" > "$OUT_DIR/full.patch" 2>"$OUT_DIR/diff.err" || true
  fi
  echo "(local git mode: gh pr checks skipped)" > "$OUT_DIR/checks.txt"
fi

if [ ! -s "$OUT_DIR/full.patch" ]; then
  echo "REVIEW_STATUS: EMPTY_DIFF"
  echo "TARGET: ${PR_NUM}"
  echo "TITLE: ${PR_TITLE}"
  if [ -s "$OUT_DIR/diff.err" ]; then
    echo "ERROR: $(cat "$OUT_DIR/diff.err")"
  else
    echo "NOTE: Diff is empty; nothing to review."
  fi
  exit 0
fi

REVIEW_KIND="INITIAL"
PREV_SHA=""
HAS_INCREMENTAL=0
INCR_LINES=0
INCR_FILES=0
if [ -f "$OUT_DIR/last_head_sha" ] && [ "$FORCE_INITIAL" -eq 0 ]; then
  PREV_SHA=$(tr -d '[:space:]' < "$OUT_DIR/last_head_sha")
fi
if [ "$FORCE_REREVIEW" -eq 1 ]; then
  REVIEW_KIND="REREVIEW"
elif [ -n "$PREV_SHA" ] && [ -n "$HEAD_SHA" ] && [ "$PREV_SHA" != "$HEAD_SHA" ]; then
  REVIEW_KIND="REREVIEW"
fi

if [ "$REVIEW_KIND" = "REREVIEW" ] && [ -n "$PREV_SHA" ] && [ -n "$HEAD_SHA" ] && [ "$PREV_SHA" != "$HEAD_SHA" ]; then
  if git cat-file -e "${PREV_SHA}^{commit}" 2>/dev/null && git cat-file -e "${HEAD_SHA}^{commit}" 2>/dev/null; then
    if git diff --no-ext-diff -U5 "$PREV_SHA" "$HEAD_SHA" > "$OUT_DIR/incremental.patch" 2>/dev/null && [ -s "$OUT_DIR/incremental.patch" ]; then
      HAS_INCREMENTAL=1
      IFS=$'\t' read -r INCR_FILES INCR_LINES <<EOF
$(awk '
/^diff --git / { files++; in_hunk = 0; next }
/^@@ / { in_hunk = 1; next }
in_hunk && (substr($0, 1, 1) == "+" || substr($0, 1, 1) == "-") { lines++ }
END { printf "%d\t%d\n", files + 0, lines + 0 }
' "$OUT_DIR/incremental.patch")
EOF
    fi
  fi
fi

LOCAL_SHA=$(git rev-parse HEAD 2>/dev/null || echo "")
LOCAL_DIRTY=$(git status --porcelain 2>/dev/null | head -n 1 || echo "")
WORKSPACE_DRIFT="NO"
if [ -n "$HEAD_SHA" ] && [ -n "$LOCAL_SHA" ] && [ "$HEAD_SHA" != "$LOCAL_SHA" ]; then
  WORKSPACE_DRIFT="YES (local HEAD ${LOCAL_SHA:0:8} != PR HEAD ${HEAD_SHA:0:8})"
elif [ -n "$LOCAL_DIRTY" ]; then
  WORKSPACE_DRIFT="LOCAL_DIRTY (working tree has uncommitted edits)"
fi

awk -v outdir="$OUT_DIR" '
function is_generated(p) {
  if (p ~ /(^|\/)(go\.sum|package-lock\.json|pnpm-lock\.yaml|yarn\.lock|Cargo\.lock|composer\.lock|Gemfile\.lock)$/) return 1
  if (p ~ /(\.pb\.go|\.gen\.go|\.min\.js|\.min\.css|\.snap)$/) return 1
  if (p ~ /^(vendor|dist|node_modules)\//) return 1
  return 0
}
function is_test(p) {
  return (p ~ /(_test\.go|\.test\.[jt]sx?|\.spec\.[jt]sx?|^test\/|\/tests?\/)/)
}
function is_non_code(p) {
  return (p ~ /\.(md|markdown|txt|rst|json|yaml|yml|toml|ini|csv|svg|html|css|xml)$/)
}
function flush_file(   safe, patchfile, score) {
  if (cur_path == "") return
  if (is_generated(cur_path)) {
    skipped_count++
    printf "- `%s` (+%d/-%d)\n", cur_path, add_cnt, del_cnt >> (outdir "/skipped_generated.md")
    return
  }
  active_files++
  total_add += add_cnt
  total_del += del_cnt

  idx++
  safe = cur_path
  gsub(/[^A-Za-z0-9._-]/, "_", safe)
  if (length(safe) > 90) safe = substr(safe, length(safe) - 89)
  patchfile = sprintf("%s/patches/%03d-%s.patch", outdir, idx, safe)
  printf "%s", buf > patchfile
  close(patchfile)

  score = 0
  if (!is_test(cur_path) && !is_non_code(cur_path)) score += 10
  if (guard_hits > 0) score += 30 + (guard_hits * 5)
  if (conc_hits > 0) score += 20
  if (sec_hits > 0) score += 20
  chg = add_cnt + del_cnt
  score += int(chg / 12)
  if (score > 99) score = 99

  printf "%03d\t%s\t+%d/-%d\t%s\n", score, cur_path, add_cnt, del_cnt, patchfile >> (outdir "/manifest_raw.tsv")
}
BEGIN {
  cur_path = ""
  in_hunk = 0
  idx = 0
  active_files = 0
  skipped_count = 0
  total_add = 0
  total_del = 0
  total_guards = 0
}
/^diff --git / {
  flush_file()
  line = $0
  sub(/^diff --git a\/.* b\//, "", line)
  cur_path = line
  buf = $0 "\n"
  in_hunk = 0
  add_cnt = 0
  del_cnt = 0
  guard_hits = 0
  conc_hits = 0
  sec_hits = 0
  hunk = ""
  next
}
{
  if (cur_path == "") next
  buf = buf $0 "\n"
  if ($0 ~ /^@@ /) {
    hunk = $0
    in_hunk = 1
    next
  }
  if (!in_hunk) next
  ch = substr($0, 1, 1)
  if (ch == "+") {
    add_cnt++
    if (!is_non_code(cur_path)) {
      if ($0 ~ /(go[[:space:]]+[A-Za-z_]|chan[[:space:]]|Mutex|RWMutex|atomic\.|WaitGroup|errgroup|context\.With|select[[:space:]]*\{)/) conc_hits++
      if ($0 ~ /(exec\.Command|os\.Remove|filepath\.Join|http\.|sql\.|unsafe\.|tls\.|jwt|token|secret|password|chmod)/) sec_hits++
    }
  } else if (ch == "-") {
    del_cnt++
    if (!is_test(cur_path) && !is_non_code(cur_path) && $0 ~ /(Lock\(|Unlock\(|RLock\(|RUnlock\(|defer[[:space:]]|if[[:space:]]+err[[:space:]]*!=[[:space:]]*nil|==[[:space:]]*nil|!=[[:space:]]*nil|Close\(|Cancel\(|Rollback\(|ctx\.Err\(|ctx\.Done\(|atomic\.)/) {
      guard_hits++
      total_guards++
      if (total_guards <= 40) {
        printf "- `%s` (%s): `%s`\n", cur_path, hunk, substr($0, 2) >> (outdir "/deleted_guards.md")
      }
    }
  }
}
END {
  flush_file()
  printf "%d\t%d\t%d\t%d\t%d\n", active_files, total_add, total_del, skipped_count, total_guards > (outdir "/stats.tsv")
}
' "$OUT_DIR/full.patch"

IFS=$'\t' read -r ACTIVE_FILES TOTAL_ADD TOTAL_DEL SKIPPED_FILES TOTAL_GUARDS < "$OUT_DIR/stats.tsv"
NET_CHANGED=$((TOTAL_ADD + TOTAL_DEL))

if [ -f "$OUT_DIR/manifest_raw.tsv" ]; then
  sort -t$'\t' -k1,1nr "$OUT_DIR/manifest_raw.tsv" > "$OUT_DIR/manifest.tsv"
else
  : > "$OUT_DIR/manifest.tsv"
fi

MODE="MULTI_ANGLE"
if [ "$FORCE_FAST" -eq 1 ]; then
  MODE="FAST"
elif [ "$FORCE_DEEP" -eq 0 ]; then
  if [ "$REVIEW_KIND" = "REREVIEW" ] && [ "$HAS_INCREMENTAL" -eq 1 ] && [ "$INCR_FILES" -le 2 ] && [ "$INCR_LINES" -lt 80 ]; then
    MODE="FAST"
  elif [ "$ACTIVE_FILES" -le 2 ] && [ "$NET_CHANGED" -lt 80 ] && [ "$TOTAL_GUARDS" -eq 0 ]; then
    MODE="FAST"
  fi
fi

echo "=== PR REVIEW BRIEFING ==="
echo "SOURCE_MODE: ${SOURCE_MODE}"
echo "PR_TARGET: ${PR_NUM}"
echo "PR_TITLE: ${PR_TITLE}"
[ -n "$PR_URL" ] && echo "PR_URL: ${PR_URL}"
echo "PR_STATE: ${PR_STATE} (draft=${IS_DRAFT})"
echo "ROUND: ${REVIEW_KIND}${PREV_SHA:+ (prev_sha=${PREV_SHA:0:8})}"
echo "HEAD_SHA: ${HEAD_SHA}"
echo "BASE_REF: ${BASE_REF} (${BASE_SHA:0:8})"
echo "WORKSPACE_DRIFT: ${WORKSPACE_DRIFT}"
echo "ACTIVE_CHANGES: ${ACTIVE_FILES} files (+${TOTAL_ADD} / -${TOTAL_DEL}, skipped_generated=${SKIPPED_FILES})"
echo "DELETED_GUARD_LINES: ${TOTAL_GUARDS}"
echo "POST_TO_GITHUB: ${ALLOW_POST}"
[ -n "$FOCUS_NOTES" ] && echo "USER_FOCUS: ${FOCUS_NOTES}"
echo "MODE: ${MODE}"
echo "DOSSIER_DIR: ${OUT_DIR}"
echo "SUMMARY_FILE: ${OUT_DIR}/meta_summary.md"
[ -s "$OUT_DIR/last_review.md" ] && echo "PRIOR_REVIEW_FILE: ${OUT_DIR}/last_review.md"
[ -s "$OUT_DIR/deleted_guards.md" ] && echo "DELETED_GUARDS_FILE: ${OUT_DIR}/deleted_guards.md"
[ "$HAS_INCREMENTAL" -eq 1 ] && echo "INCREMENTAL_PATCH_FILE: ${OUT_DIR}/incremental.patch (${INCR_FILES} files, ${INCR_LINES} changed lines)"

echo ""
echo "--- CI CHECKS SNAPSHOT ---"
head -n 20 "$OUT_DIR/checks.txt" 2>/dev/null || true

echo ""
echo "--- RISK-RANKED CHANGED FILES (score | path | +/- | patch_file) ---"
head -n 25 "$OUT_DIR/manifest.tsv" 2>/dev/null || true
TOTAL_MANIFEST=$(wc -l < "$OUT_DIR/manifest.tsv" | tr -d ' ')
if [ "${TOTAL_MANIFEST:-0}" -gt 25 ]; then
  echo "... (${TOTAL_MANIFEST} active files total; full table in ${OUT_DIR}/manifest.tsv)"
fi

if [ -s "$OUT_DIR/deleted_guards.md" ]; then
  echo ""
  echo "--- DELETED GUARD / ERROR / LOCK LINES ---"
  head -n 20 "$OUT_DIR/deleted_guards.md"
fi

# 16KB cap stays safely below bash's 24KB offload and 50KB truncation thresholds.
if [ "$MODE" = "FAST" ]; then
  INLINE_MAX_BYTES=16384
  INLINE_BYTES=0
  if [ "$REVIEW_KIND" = "REREVIEW" ] && [ "$HAS_INCREMENTAL" -eq 1 ]; then
    INLINE_BYTES=$(wc -c < "$OUT_DIR/incremental.patch" | tr -d ' ')
    if [ "${INLINE_BYTES:-0}" -le "$INLINE_MAX_BYTES" ]; then
      echo ""
      echo "--- INLINE PATCH FOR FAST-PATH REVIEW ---"
      cat "$OUT_DIR/incremental.patch"
    else
      echo ""
      echo "INLINE_PATCH: OMITTED (${INLINE_BYTES} bytes > ${INLINE_MAX_BYTES}; read ${OUT_DIR}/incremental.patch via read_file)"
    fi
  else
    while IFS=$'\t' read -r _ _ _ pf; do
      [ -f "$pf" ] || continue
      sz=$(wc -c < "$pf" | tr -d ' ')
      INLINE_BYTES=$((INLINE_BYTES + sz))
    done < "$OUT_DIR/manifest.tsv"
    if [ "${INLINE_BYTES:-0}" -le "$INLINE_MAX_BYTES" ]; then
      echo ""
      echo "--- INLINE PATCH FOR FAST-PATH REVIEW ---"
      while IFS=$'\t' read -r _ _ _ pf; do
        [ -f "$pf" ] && cat "$pf"
      done < "$OUT_DIR/manifest.tsv"
    else
      echo ""
      echo "INLINE_PATCH: OMITTED (${INLINE_BYTES} bytes > ${INLINE_MAX_BYTES}; read the .patch files listed in manifest.tsv via read_file)"
    fi
  fi
fi
