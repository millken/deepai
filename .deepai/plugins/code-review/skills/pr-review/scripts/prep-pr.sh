#!/usr/bin/env bash
# macOS Bash 3.2+ & BSD awk compatible; noglob prevents focus notes like pkg/* or [2] from expanding.
set -fuo pipefail

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
SCRIPT_PATH="${SCRIPT_DIR}/$(basename "$0")"
TEMPLATES_FILE="${SCRIPT_DIR}/../references/templates.md"
RAW_ARGS="${SKILL_ARGS:-$*}"
REPO_ROOT=$(git rev-parse --show-toplevel 2>/dev/null || pwd)
cd "$REPO_ROOT"

PR_TARGET=""
PR_TARGETS=()
IS_EXPLICIT_PR=0
AUDIT_TARGET=""
FORCE_AUDIT=0
FORCE_REREVIEW=0
FORCE_INITIAL=0
FINAL_GATE=0
ROUND_HINT=""
ALLOW_POST=0
EXPLICIT_POST_FLAG=0
FIRST_POS_SEEN=0
IN_FOCUS=0
EXPECT_NEXT_PR=0
PENDING_CONN=""
RANGE_FROM=""
RANGE_ERR=""
MAX_PR_RANGE=20
FOCUS_NOTES=""
LEGACY_MODE_FLAG=""

case "$RAW_ARGS" in
  *--audit*|*审计*|*生产环境*|*模块审查*|*审查模块*|*审查*) FORCE_AUDIT=1 ;;
esac

extract_template() {
  local kind="$1"
  [ -f "$TEMPLATES_FILE" ] || return 0
  awk -v s="<!-- TEMPLATE:${kind} -->" -v e="<!-- /TEMPLATE:${kind} -->" '
    $0 == s { on_flag = 1; next }
    $0 == e { on_flag = 0; exit }
    on_flag { print }
  ' "$TEMPLATES_FILE"
}

flush_pending_conn() {
  RANGE_FROM=""
  if [ -n "$PENDING_CONN" ]; then
    FOCUS_NOTES="${FOCUS_NOTES:+$FOCUS_NOTES }$PENDING_CONN"
    PENDING_CONN=""
    if [ "${#PR_TARGETS[@]}" -gt 0 ] || [ -n "$PR_TARGET" ]; then
      IN_FOCUS=1
    fi
  fi
}

add_pr_target() {
  local item="$1" explicit="$2" existing=""
  PENDING_CONN=""
  for existing in "${PR_TARGETS[@]+"${PR_TARGETS[@]}"}"; do
    [ "$existing" = "$item" ] && return 0
  done
  PR_TARGETS+=("$item")
  if [ -z "$PR_TARGET" ]; then
    PR_TARGET="$item"
  fi
  if [ "$explicit" -eq 1 ]; then
    IS_EXPLICIT_PR=1
  fi
  FIRST_POS_SEEN=1
}

apply_review_suffix() {
  local s="$1" r_num=""
  case "$s" in
    *终审*) FORCE_REREVIEW=1; FINAL_GATE=1 ;;
    *复审*|*再审*)
      FORCE_REREVIEW=1
      r_num=$(printf '%s' "$s" | sed -E 's/^.*(复审|再审)\[?([0-9]+)\]?$/\2/')
      printf '%s' "$r_num" | grep -Eq '^[0-9]+$' && ROUND_HINT="$r_num"
      ;;
    *初审*) FORCE_INITIAL=1 ;;
  esac
}

try_parse_pr_urls() {
  local t="$1" norm="" had_trailing=0 part=""
  local parts=()
  norm=$(printf '%s' "$t" | sed -E 's/(，|、|;|；)/,/g')
  case "$norm" in
    *,) had_trailing=1 ;;
  esac
  norm=$(printf '%s' "$norm" | sed -E 's/,+/,/g; s/^,//; s/,$//')
  [ -z "$norm" ] && return 1
  IFS=, read -r -a parts <<< "$norm"
  for part in "${parts[@]+"${parts[@]}"}"; do
    printf '%s' "$part" | grep -Eq '^https://github\.com/[^/]+/[^/]+/pull/[0-9]+(/.*)?$' || return 1
  done
  if [ "${#PR_TARGETS[@]}" -gt 0 ] && [ "$IN_FOCUS" -eq 1 ] && [ "$EXPECT_NEXT_PR" -eq 0 ]; then
    return 1
  fi
  for part in "${parts[@]+"${parts[@]}"}"; do
    add_pr_target "$part" 1
  done
  EXPECT_NEXT_PR="$had_trailing"
  return 0
}

expand_pr_range() {
  local s="$1" e="$2" label="$3" sn=0 en=0 span=0 cur=0
  sn=$((10#$s))
  en=$((10#$e))
  if [ "$sn" -le 0 ] || [ "$en" -lt "$sn" ]; then
    return 1
  fi
  span=$((en - sn + 1))
  if [ "$span" -gt "$MAX_PR_RANGE" ]; then
    RANGE_ERR="PR range '${label}' spans ${span} PRs (max ${MAX_PR_RANGE} per batch)."
    return 2
  fi
  cur="$sn"
  while [ "$cur" -le "$en" ]; do
    add_pr_target "$cur" 1
    cur=$((cur + 1))
  done
  return 0
}

parse_range_bounds() {
  local item="$1" norm_r="" s="" e=""
  if printf '%s' "$item" | grep -Eq '^#[0-9]+\.\.#?[0-9]+$'; then
    norm_r=$(printf '%s' "$item" | sed -E 's/^#([0-9]+)\.\.#?([0-9]+)$/\1:\2/')
  elif printf '%s' "$item" | grep -Eq '^#[0-9]+(~|～)#?[0-9]+$|^[0-9]+(~|～)#[0-9]+$'; then
    norm_r=$(printf '%s' "$item" | sed -E 's/^#?([0-9]+)(~|～)#?([0-9]+)$/\1:\3/')
  elif printf '%s' "$item" | grep -Eq '^#?[0-9]+(-|－|–|—|到|至)#?[0-9]+$'; then
    norm_r=$(printf '%s' "$item" | sed -E 's/^#?([0-9]+)(-|－|–|—|到|至)#?([0-9]+)$/\1:\3/')
  else
    return 1
  fi
  s="${norm_r%%:*}"
  e="${norm_r##*:}"
  if [ "$((10#$s))" -le 0 ] || [ "$((10#$e))" -lt "$((10#$s))" ]; then
    return 1
  fi
  printf '%s:%s' "$s" "$e"
  return 0
}

try_parse_pr_numbers() {
  local t="$1" core="" suffix="" norm="" had_trailing=0 is_list=0 has_hash=0 has_range=0 part="" num="" explicit=0 bounds="" s="" e="" span=0
  local parts=()
  core=$(printf '%s' "$t" | sed -E 's/((待)?(审查|评审|初审|复审|再审|终审)(\[[0-9]+\]|[0-9]+)?)$//')
  suffix="${t#"$core"}"
  norm=$(printf '%s' "$core" | sed -E 's/(，|、|;|；)/,/g')
  if printf '%s' "$norm" | grep -Eq '^#[0-9]+(/#?[0-9]+)+$'; then
    norm=$(printf '%s' "$norm" | tr '/' ',')
  fi
  case "$norm" in
    *,) had_trailing=1 ;;
  esac
  norm=$(printf '%s' "$norm" | sed -E 's/,+/,/g; s/^,//; s/,$//')
  [ -z "$norm" ] && return 1

  case "$norm" in
    *,*) is_list=1 ;;
  esac
  case "$norm" in
    \#*) has_hash=1 ;;
  esac

  IFS=, read -r -a parts <<< "$norm"
  for part in "${parts[@]+"${parts[@]}"}"; do
    if printf '%s' "$part" | grep -Eq '^#?[0-9]+$'; then
      case "$part" in
        \#*) has_hash=1 ;;
      esac
    elif bounds=$(parse_range_bounds "$part"); then
      has_range=1
      case "$part" in
        \#*) has_hash=1 ;;
      esac
      s="${bounds%%:*}"
      e="${bounds##*:}"
      span=$((10#$e - 10#$s + 1))
      if [ "$span" -gt "$MAX_PR_RANGE" ]; then
        RANGE_ERR="PR range '${part}' spans ${span} PRs (max ${MAX_PR_RANGE} per batch)."
        return 0
      fi
    else
      return 1
    fi
  done

  if [ "${#PR_TARGETS[@]}" -gt 0 ] || [ -n "$PR_TARGET" ]; then
    if [ "$IN_FOCUS" -eq 1 ]; then
      return 1
    fi
    if [ "$is_list" -eq 0 ] && [ "$has_hash" -eq 0 ] && [ "$EXPECT_NEXT_PR" -eq 0 ]; then
      return 1
    fi
  fi

  if [ -n "$RANGE_FROM" ] && [ "${#parts[@]}" -eq 1 ] && [ "$has_range" -eq 0 ]; then
    num="${parts[0]#\#}"
    s="$RANGE_FROM"
    RANGE_FROM=""
    expand_pr_range "$s" "$num" "#${s}-#${num}" || {
      local rc=$?
      [ "$rc" -eq 2 ] && return 0
      return 1
    }
    [ -n "$suffix" ] && apply_review_suffix "$suffix"
    EXPECT_NEXT_PR="$had_trailing"
    return 0
  fi

  RANGE_FROM=""
  for part in "${parts[@]+"${parts[@]}"}"; do
    if printf '%s' "$part" | grep -Eq '^#?[0-9]+$'; then
      num="${part#\#}"
      explicit=0
      if [ "$is_list" -eq 1 ] || [ "$has_hash" -eq 1 ] || [ "$has_range" -eq 1 ] || [ -n "$suffix" ] || [ "$had_trailing" -eq 1 ] || ! git rev-parse --verify "${num}^{commit}" >/dev/null 2>&1; then
        explicit=1
      fi
      add_pr_target "$num" "$explicit"
    else
      bounds=$(parse_range_bounds "$part")
      s="${bounds%%:*}"
      e="${bounds##*:}"
      expand_pr_range "$s" "$e" "$part" || {
        local rc=$?
        [ "$rc" -eq 2 ] && return 0
        return 1
      }
    fi
  done
  [ -n "$suffix" ] && apply_review_suffix "$suffix"
  EXPECT_NEXT_PR="$had_trailing"
  return 0
}

handle_free_token() {
  local t="$1" cand=""
  if [ "$t" = "." ] || [ "$t" = "./" ] || [ "$t" = "$REPO_ROOT" ] || [ "$t" = "${REPO_ROOT}/" ]; then
    cand="."
  else
    cand="${t#"$REPO_ROOT"/}"
    cand="${cand#./}"
    cand="${cand%/}"
    if [ -n "$cand" ] && [ ! -e "$cand" ]; then
      cand=$(printf '%s' "$cand" | sed -E 's/^(请|帮我)?(只读)?(代码|模块)?(待)?(审查|审计|评审|初审|复审|再审|终审)//')
      if [ "$cand" != "$t" ] && [ -n "$cand" ]; then
        case "$cand" in
          \#*)
            if try_parse_pr_numbers "$cand"; then
              apply_review_suffix "${t%"$cand"}"
              return 0
            fi
            ;;
        esac
      fi
      cand="${cand#"$REPO_ROOT"/}"
      cand="${cand#./}"
      cand="${cand%/}"
      [ -z "$cand" ] && return 0
    fi
  fi

  if [ -z "$PR_TARGET" ] && [ -z "$AUDIT_TARGET" ] && [ -n "$cand" ] && [ -e "$cand" ] && { [ "$FIRST_POS_SEEN" -eq 0 ] || [ "$FORCE_AUDIT" -eq 1 ]; }; then
    AUDIT_TARGET="$cand"
    FIRST_POS_SEEN=1
    EXPECT_NEXT_PR=0
  elif [ "$FIRST_POS_SEEN" -eq 0 ] && [ "$FORCE_AUDIT" -eq 0 ] && [ -z "$PR_TARGET" ] && [ -z "$AUDIT_TARGET" ] && git rev-parse --verify "${t}^{commit}" >/dev/null 2>&1; then
    PR_TARGET="$t"
    FIRST_POS_SEEN=1
    EXPECT_NEXT_PR=0
  else
    flush_pending_conn
    FIRST_POS_SEEN=1
    EXPECT_NEXT_PR=0
    if [ "${#PR_TARGETS[@]}" -gt 0 ] || [ -n "$PR_TARGET" ]; then
      IN_FOCUS=1
    fi
    FOCUS_NOTES="${FOCUS_NOTES:+$FOCUS_NOTES }$t"
  fi
}

TOKENS=()
if [ -n "$RAW_ARGS" ]; then
  read -r -a TOKENS <<< "$RAW_ARGS"
fi

for tok in "${TOKENS[@]+"${TOKENS[@]}"}"; do
  case "$tok" in
    --fast|--deep)
      LEGACY_MODE_FLAG="${LEGACY_MODE_FLAG:+$LEGACY_MODE_FLAG, }$tok"
      ;;
    --audit|audit|审计|模块审查|审查模块) FORCE_AUDIT=1 ;;
    --comment|--post)
      ALLOW_POST=1
      EXPLICIT_POST_FLAG=1
      ;;
    --no-comment|--no-post)
      ALLOW_POST=0
      EXPLICIT_POST_FLAG=1
      ;;
    https://github.com/*/pull/*)
      if ! try_parse_pr_urls "$tok"; then
        handle_free_token "$tok"
      fi
      ;;
    *..*)
      case "$tok" in
        \#*)
          if try_parse_pr_numbers "$tok"; then
            continue
          fi
          ;;
      esac
      flush_pending_conn
      FIRST_POS_SEEN=1
      EXPECT_NEXT_PR=0
      if [ -z "$PR_TARGET" ]; then
        PR_TARGET="$tok"
      else
        IN_FOCUS=1
        FOCUS_NOTES="${FOCUS_NOTES:+$FOCUS_NOTES }$tok"
      fi
      ;;
    \#*[0-9]*|[0-9]*)
      if ! try_parse_pr_numbers "$tok"; then
        handle_free_token "$tok"
      fi
      ;;
    -|~|－|～|–|—|到|至)
      if [ "${#PR_TARGETS[@]}" -gt 0 ] && [ "$IN_FOCUS" -eq 0 ]; then
        last_pr="${PR_TARGETS[$(( ${#PR_TARGETS[@]} - 1 ))]}"
        if printf '%s' "$last_pr" | grep -Eq '^[0-9]+$'; then
          RANGE_FROM="$last_pr"
          EXPECT_NEXT_PR=1
          PENDING_CONN="$tok"
        else
          handle_free_token "$tok"
        fi
      else
        handle_free_token "$tok"
      fi
      ;;
    和|与|\&|and|,|，|、)
      if [ "${#PR_TARGETS[@]}" -gt 0 ] && [ "$IN_FOCUS" -eq 0 ]; then
        RANGE_FROM=""
        EXPECT_NEXT_PR=1
        case "$tok" in
          ,|，|、) ;;
          *) PENDING_CONN="$tok" ;;
        esac
      else
        handle_free_token "$tok"
      fi
      ;;
    --final|final|终审|待终审)
      flush_pending_conn
      EXPECT_NEXT_PR=0
      FORCE_REREVIEW=1
      FINAL_GATE=1
      ;;
    --rereview|rereview|re-review|*复审*|*再审*)
      if printf '%s' "$tok" | grep -Eq '^(--rereview|rereview|re-review|(待)?(复审|再审)(\[[0-9]+\]|[0-9]+)?)$'; then
        flush_pending_conn
        EXPECT_NEXT_PR=0
        FORCE_REREVIEW=1
        r_num=$(printf '%s' "$tok" | sed -E 's/^.*(复审|再审)\[?([0-9]+)\]?$/\2/')
        printf '%s' "$r_num" | grep -Eq '^[0-9]+$' && ROUND_HINT="$r_num"
      else
        handle_free_token "$tok"
      fi
      ;;
    \[[0-9]*\])
      r_num="${tok#\[}"
      r_num="${r_num%\]}"
      if [ "$FORCE_REREVIEW" -eq 1 ] && [ -n "$r_num" ]; then
        ROUND_HINT="$r_num"
      else
        handle_free_token "$tok"
      fi
      ;;
    --initial|initial|初审|待初审)
      flush_pending_conn
      EXPECT_NEXT_PR=0
      FORCE_INITIAL=1
      ;;
    待审查|待评审|评审|审查|review)
      flush_pending_conn
      EXPECT_NEXT_PR=0
      ;;
    *)
      handle_free_token "$tok"
      ;;
  esac
done
flush_pending_conn

if [ -n "$RANGE_ERR" ]; then
  echo "REVIEW_STATUS: INVALID_RANGE"
  echo "ERROR: ${RANGE_ERR}"
  exit 0
fi

# Auto-enable POST_TO_GITHUB when the prompt explicitly asks to reply/comment/post to the PR
# (unless overridden by --comment/--post/--no-comment/--no-post or negated in natural language).
if [ "$EXPLICIT_POST_FLAG" -eq 0 ] && [ -n "$RAW_ARGS" ]; then
  RAW_ARGS_LC=$(printf '%s' "$RAW_ARGS" | LC_ALL=C tr 'A-Z' 'a-z')
  POST_NEGATED=0
  if printf '%s' "$RAW_ARGS_LC" | grep -Eq '(不要|别|勿|无需|不用|先不|暂不)(直接)?(回复|评论|发到|发布|贴到|回帖|提交|发表)|不(直接)?(回复|评论|发|发布|贴)[[:space:]]*(审查|评审|复审|终审)?(结果|报告|意见|评论)?[[:space:]]*(到|至|给|进)?[[:space:]]*(此|该|这个|本)?[[:space:]]*(pr|pull[[:space:]]*request|github|#[0-9]+)([^a-z0-9_-]|$)|不(直接)?(回复|评论|发布)([[:space:]]*$|[[:space:]]*(,|，|。|;|；|!|！))|仅本地|只本地|local[[:space:]]+only|(don'\''t|do[[:space:]]+not|no)[[:space:]]+(comment|post|reply|publish)'; then
    POST_NEGATED=1
  fi
  if [ "$POST_NEGATED" -eq 0 ] && printf '%s' "$RAW_ARGS_LC" | grep -Eq '(回复|评论|发布|发表|贴|发|同步|提交|写入|写)[[:space:]]*(审查|评审|复审|终审)?(结果|报告|意见|评论)?[[:space:]]*(到|至|给|进)?[[:space:]]*(此|该|这个|本)?[[:space:]]*(pr|pull[[:space:]]*request|github|#[0-9]+)([^a-z0-9_-]|$)|(并|顺便|同时|顺手|自动)[[:space:]]*(直接)?(回复|评论|发布评论|发表评论|提交评论|(comment|post)([^a-z0-9_-]|$))|(,|，|;|；)[[:space:]]*(直接|顺便|同时|自动)?(回复|发布评论|发表评论|提交评论|贴评论)([[:space:]]*$|[[:space:]]*(,|，|。|;|；|!|！))|(发布|发表|提交)[[:space:]]*评论|(^|[^a-z0-9_-])(comment|post|reply|publish)[[:space:]]+(on|to)[[:space:]]+(the[[:space:]]+|this[[:space:]]+)?(pr|pull[[:space:]]*request|github)([^a-z0-9_-]|$)|(^|[^a-z0-9_-])(and|then)[[:space:]]+(comment|post|reply)([^a-z0-9_-]|$)|(^|[^a-z0-9_-])(post|publish)[[:space:]]+(a[[:space:]]+|the[[:space:]]+)?(pr[[:space:]]+)?(comment|review)([^a-z0-9_-]|$)'; then
    ALLOW_POST=1
  fi
fi

TMP_ROOT="${TMPDIR:-/tmp}"
TMP_ROOT="${TMP_ROOT%/}"
REPO_KEY=$(printf '%s' "$REPO_ROOT" | cksum | awk '{print $1}')
BASE_TMP="${TMP_ROOT}/deepai-code-review/repo-${REPO_KEY}"
mkdir -p "$BASE_TMP"

if [ "${PREP_PR_BATCH_CHILD:-0}" -eq 0 ] && [ "${#PR_TARGETS[@]}" -gt 1 ]; then
  BATCH_TMP="${BASE_TMP}/batch.$$"
  mkdir -p "$BATCH_TMP"
  trap 'rm -rf "$BATCH_TMP"' EXIT

  SHARED_ARGS=""
  [ "$FINAL_GATE" -eq 1 ] && SHARED_ARGS="${SHARED_ARGS:+$SHARED_ARGS }--final"
  if [ "$FINAL_GATE" -eq 0 ] && [ "$FORCE_REREVIEW" -eq 1 ]; then
    SHARED_ARGS="${SHARED_ARGS:+$SHARED_ARGS }--rereview"
    [ -n "$ROUND_HINT" ] && SHARED_ARGS="${SHARED_ARGS:+$SHARED_ARGS }[${ROUND_HINT}]"
  fi
  [ "$FORCE_INITIAL" -eq 1 ] && SHARED_ARGS="${SHARED_ARGS:+$SHARED_ARGS }--initial"
  if [ "$ALLOW_POST" -eq 1 ]; then
    SHARED_ARGS="${SHARED_ARGS:+$SHARED_ARGS }--comment"
  else
    SHARED_ARGS="${SHARED_ARGS:+$SHARED_ARGS }--no-comment"
  fi
  [ -n "$FOCUS_NOTES" ] && SHARED_ARGS="${SHARED_ARGS:+$SHARED_ARGS }${FOCUS_NOTES}"

  PR_COUNT="${#PR_TARGETS[@]}"
  CHILD_MAX_BYTES=$((19456 / PR_COUNT))
  [ "$CHILD_MAX_BYTES" -lt 1024 ] && CHILD_MAX_BYTES=1024

  PR_LIST_DISPLAY=""
  for pt in "${PR_TARGETS[@]}"; do
    case "$pt" in
      https://*) disp_target="$pt" ;;
      *) disp_target="#${pt}" ;;
    esac
    PR_LIST_DISPLAY="${PR_LIST_DISPLAY:+${PR_LIST_DISPLAY}, }${disp_target}"
  done

  echo "=== MULTI-PR REVIEW BRIEFING ==="
  echo "SOURCE_MODE: gh"
  echo "PR_COUNT: ${PR_COUNT}"
  echo "PR_TARGETS: ${PR_LIST_DISPLAY}"
  echo "POST_TO_GITHUB: ${ALLOW_POST}"
  echo "SCRIPTS_DIR: ${SCRIPT_DIR}"
  [ -n "$FOCUS_NOTES" ] && echo "USER_FOCUS: ${FOCUS_NOTES}"
  echo "NOTE: Review each PR below independently using its own DOSSIER_DIR (call finish-review.sh per PR)."

  IDX=0
  ACTIVE_JOBS=0
  for pt in "${PR_TARGETS[@]}"; do
    IDX=$((IDX + 1))
    case "$pt" in
      https://*) arg_target="$pt" ;;
      *) arg_target="#${pt}" ;;
    esac
    child_args="${arg_target}${SHARED_ARGS:+ ${SHARED_ARGS}}"
    (
      PREP_PR_BATCH_CHILD=1 PREP_PR_MAX_BYTES="$CHILD_MAX_BYTES" SKILL_ARGS="$child_args" \
        "${BASH:-bash}" "$SCRIPT_PATH" > "${BATCH_TMP}/${IDX}.out" 2> "${BATCH_TMP}/${IDX}.err" || true
    ) &
    ACTIVE_JOBS=$((ACTIVE_JOBS + 1))
    if [ "$ACTIVE_JOBS" -ge 4 ]; then
      wait
      ACTIVE_JOBS=0
    fi
  done
  wait

  IDX=0
  for pt in "${PR_TARGETS[@]}"; do
    IDX=$((IDX + 1))
    case "$pt" in
      https://*) disp_target="$pt" ;;
      *) disp_target="#${pt}" ;;
    esac
    echo ""
    echo ">>> [${IDX}/${PR_COUNT}] TARGET ${disp_target} <<<"
    if [ -s "${BATCH_TMP}/${IDX}.out" ]; then
      cat "${BATCH_TMP}/${IDX}.out"
    elif [ -s "${BATCH_TMP}/${IDX}.err" ]; then
      echo "REVIEW_STATUS: SCRIPT_ERROR"
      echo "ERROR: $(tr '\n' ' ' < "${BATCH_TMP}/${IDX}.err")"
    else
      echo "REVIEW_STATUS: SCRIPT_ERROR"
      echo "ERROR: Empty output while preparing ${disp_target}"
    fi
  done

  BATCH_TMPL_KIND="INITIAL"
  [ "$FORCE_REREVIEW" -eq 1 ] && BATCH_TMPL_KIND="REREVIEW"
  echo ""
  echo "--- ACTIVE REPORT TEMPLATE (USE DIRECTLY; DO NOT READ templates.md) ---"
  extract_template "$BATCH_TMPL_KIND"
  exit 0
fi

SOURCE_MODE="gh"
GREP_WORKTREE=0
PR_NUM=""
PR_STATE="OPEN"
IS_DRAFT="false"
BASE_REF=""
BASE_SHA=""
HEAD_REF=""
HEAD_SHA=""
PR_URL=""
PR_TITLE=""

if [ -z "$PR_TARGET" ] && { [ "$FORCE_AUDIT" -eq 1 ] || { [ -n "$AUDIT_TARGET" ] && [ "$FORCE_INITIAL" -eq 0 ] && [ "$FORCE_REREVIEW" -eq 0 ]; }; }; then
  SOURCE_MODE="audit"
  if [ -z "$AUDIT_TARGET" ]; then
    echo "REVIEW_STATUS: AUDIT_TARGET_REQUIRED"
    echo "TARGET: --audit"
    echo "ERROR: No module path resolved from '${RAW_ARGS}'. Pass an existing path, e.g. '审查 pkg/skill' or '--audit pkg/skill'."
    exit 0
  fi
fi

META_RAW="${BASE_TMP}/probe_pr_raw.$$"
META_ERR="${BASE_TMP}/probe_pr_err.$$"
trap 'rm -f "$META_RAW" "$META_ERR"' EXIT

# Single gh pr view call emits TSV metadata on line 1 and summary markdown from line 2.
GH_JQ='([.number, .state, .isDraft, .baseRefName, .baseRefOid, .headRefName, .headRefOid, .url, (.title | gsub("[\t\r\n]"; " "))] | @tsv) + "\n# PR #\(.number): \(.title)\n- URL: \(.url)\n- Author: \(.author.login // "unknown")\n- State: \(.state) (draft=\(.isDraft))\n- Branches: \(.headRefName) -> \(.baseRefName)\n\n## Description\n\(.body // "(empty)")\n\n## Recent PR Comments\n" + (if (.comments | length) == 0 then "(none)\n" else (.comments[-8:] | map("- **@\(.author.login // "user")** (\(.createdAt)): \(.body | gsub("\r"; ""))") | join("\n\n")) end) + "\n\n## Recent Reviews\n" + (if (.reviews | length) == 0 then "(none)\n" else (.reviews[-8:] | map("- **@\(.author.login // "user")** [\(.state)]: \(.body // "" | gsub("\r"; ""))") | join("\n\n")) end)'

if [ "$SOURCE_MODE" = "gh" ]; then
  if command -v gh >/dev/null 2>&1 && ! printf '%s' "$PR_TARGET" | grep -Eq '\.\.'; then
    gh pr view ${PR_TARGET:+"$PR_TARGET"} \
      --json number,state,isDraft,baseRefName,baseRefOid,headRefName,headRefOid,url,title,author,body,comments,reviews \
      --jq "$GH_JQ" > "$META_RAW" 2>"$META_ERR" || SOURCE_MODE="git"
  else
    SOURCE_MODE="git"
  fi
fi

if [ "$SOURCE_MODE" = "git" ] && [ "$IS_EXPLICIT_PR" -eq 1 ]; then
  echo "REVIEW_STATUS: PR_NOT_FOUND"
  echo "TARGET: #${PR_TARGET#\#}"
  [ -n "$ROUND_HINT" ] && echo "ROUND_HINT: ${ROUND_HINT}"
  if [ -s "$META_ERR" ]; then
    echo "ERROR: $(tr '\n' ' ' < "$META_ERR" | sed -E 's/[[:space:]]+/ /g')"
  else
    echo "ERROR: Unable to load PR '${PR_TARGET}' via gh CLI (check PR number or gh auth status)."
  fi
  exit 0
fi

reset_dossier() {
  local dir="$1"
  if [ -d "$dir/wt" ]; then
    git worktree remove --force "$dir/wt" >/dev/null 2>&1 || rm -rf "$dir/wt"
    git worktree prune >/dev/null 2>&1 || true
  fi
  mkdir -p "$dir"
  find "$dir" -mindepth 1 -maxdepth 1 ! -name last_head_sha ! -name last_review.md -exec rm -rf {} +
  mkdir -p "$dir/patches" "$dir/.meta"
}

if [ "$SOURCE_MODE" = "audit" ]; then
  GREP_WORKTREE=1
  HEAD_REF=$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "HEAD")
  HEAD_SHA=$(git rev-parse HEAD 2>/dev/null || echo "")
  SLUG=$(printf '%s' "audit-${AUDIT_TARGET}-${HEAD_REF}" | tr '/: .' '____')
  OUT_DIR="${BASE_TMP}/${SLUG}"
  reset_dossier "$OUT_DIR"

  PR_NUM="audit:${AUDIT_TARGET}"
  PR_TITLE="Module production audit (${AUDIT_TARGET} @ ${HEAD_REF})"
  EMPTY_TREE=$(git hash-object -t tree /dev/null)
  ISSUE_QUERY="${AUDIT_TARGET##*/}"
  [ "$ISSUE_QUERY" = "." ] && ISSUE_QUERY=""

  {
    echo "# Module Audit: ${AUDIT_TARGET}"
    echo "- Head: ${HEAD_REF} (${HEAD_SHA})"
    echo ""
    echo "## Build & Manifest Files"
    git ls-files -- "$AUDIT_TARGET" 2>/dev/null | grep -E '(^|/)(build\.zig(\.zon)?|go\.mod|Cargo\.toml|package\.json|Makefile)$' | head -n 15 || true
    echo ""
    echo "## Recent Commits"
    git log --oneline -n 10 -- "$AUDIT_TARGET" 2>/dev/null || true
  } > "$OUT_DIR/meta_summary.md"

  git -c core.quotePath=false diff --no-ext-diff -U0 "$EMPTY_TREE" -- "$AUDIT_TARGET" > "$OUT_DIR/full.patch" 2>"$OUT_DIR/diff.err" &
  PID_DIFF=$!
  if command -v gh >/dev/null 2>&1; then
    gh issue list --state all --limit 25 ${ISSUE_QUERY:+--search "$ISSUE_QUERY"} > "$OUT_DIR/checks.txt" 2>&1 &
    PID_CHECKS=$!
    wait "$PID_CHECKS" || true
  else
    echo "(gh unavailable: skip remote issue check)" > "$OUT_DIR/checks.txt"
  fi
  wait "$PID_DIFF" || true
elif [ "$SOURCE_MODE" = "gh" ] && [ -s "$META_RAW" ]; then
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
  TARGET_REF="${PR_TARGET:-HEAD}"
  case "$TARGET_REF" in
    *..*)
      RANGE="$TARGET_REF"
      LHS="${RANGE%%..*}"
      RHS="${RANGE##*..}"
      [ -z "$RHS" ] && RHS="HEAD"
      BASE_REF="$LHS"
      BASE_SHA=$(git rev-parse --verify "${LHS}^{commit}" 2>/dev/null || echo "")
      RHS_SHA=$(git rev-parse --verify "${RHS}^{commit}" 2>/dev/null || echo "")
      ;;
    *)
      RHS="$TARGET_REF"
      RHS_SHA=$(git rev-parse --verify "${RHS}^{commit}" 2>/dev/null || echo "")
      if [ -z "$RHS_SHA" ]; then
        echo "REVIEW_STATUS: INVALID_TARGET"
        echo "TARGET: ${TARGET_REF}"
        echo "ERROR: Unknown git revision or path '${TARGET_REF}'."
        exit 0
      fi
      DEFAULT_BASE=$(git symbolic-ref refs/remotes/origin/HEAD 2>/dev/null | sed 's@^refs/remotes/@@' || true)
      if [ -z "$DEFAULT_BASE" ]; then
        for cand in origin/main origin/master main master; do
          if git rev-parse --verify "$cand" >/dev/null 2>&1; then
            DEFAULT_BASE="$cand"
            break
          fi
        done
      fi
      MERGE_BASE=$([ -n "$DEFAULT_BASE" ] && git merge-base "$DEFAULT_BASE" "$RHS" 2>/dev/null || echo "")
      if [ -n "$MERGE_BASE" ] && [ "$MERGE_BASE" != "$RHS_SHA" ]; then
        RANGE="${MERGE_BASE}..${RHS}"
        BASE_REF="$DEFAULT_BASE"
        BASE_SHA="$MERGE_BASE"
      elif [ "$RHS" = "HEAD" ]; then
        RANGE="HEAD"
        BASE_REF="HEAD"
        GREP_WORKTREE=1
      else
        RANGE="${RHS}~1..${RHS}"
        BASE_REF="${RHS}~1"
      fi
      ;;
  esac
  if [ "$RHS" = "HEAD" ]; then
    HEAD_REF=$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo "HEAD")
  else
    HEAD_REF="$RHS"
  fi
  HEAD_SHA="$RHS_SHA"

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
  git -c core.quotePath=false diff --no-ext-diff -U5 "$RANGE" > "$OUT_DIR/full.patch" 2>"$OUT_DIR/diff.err" || true
  echo "(local git mode: gh pr checks skipped)" > "$OUT_DIR/checks.txt"
fi

if [ ! -s "$OUT_DIR/full.patch" ]; then
  echo "REVIEW_STATUS: EMPTY_DIFF"
  echo "TARGET: ${PR_NUM}"
  echo "TITLE: ${PR_TITLE}"
  if [ -s "$OUT_DIR/diff.err" ]; then
    echo "ERROR: $(cat "$OUT_DIR/diff.err")"
  else
    echo "NOTE: Diff or tracked target scope is empty; nothing to review."
  fi
  exit 0
fi

REVIEW_KIND="INITIAL"
PREV_SHA=""
HAS_INCREMENTAL=0
INCR_LINES=0
INCR_FILES=0
if [ "$SOURCE_MODE" = "audit" ]; then
  REVIEW_KIND="AUDIT"
else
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
      if git -c core.quotePath=false diff --no-ext-diff -U5 "$PREV_SHA" "$HEAD_SHA" > "$OUT_DIR/incremental.patch" 2>/dev/null && [ -s "$OUT_DIR/incremental.patch" ]; then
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
fi

LOCAL_SHA=$(git rev-parse HEAD 2>/dev/null || echo "")
LOCAL_DIRTY=$(git status --porcelain 2>/dev/null | head -n 1 || echo "")
WORKSPACE_DRIFT="NO"
if [ "$GREP_WORKTREE" -eq 0 ] && [ -n "$HEAD_SHA" ] && [ -n "$LOCAL_SHA" ] && [ "$HEAD_SHA" != "$LOCAL_SHA" ]; then
  WORKSPACE_DRIFT="YES (local HEAD ${LOCAL_SHA:0:8} != PR HEAD ${HEAD_SHA:0:8})"
elif [ "$GREP_WORKTREE" -eq 0 ] && [ -n "$LOCAL_DIRTY" ]; then
  WORKSPACE_DRIFT="LOCAL_DIRTY (working tree has uncommitted edits)"
fi

printf '%s\n' "$REPO_ROOT" > "$OUT_DIR/.meta/repo_root"
printf '%s\n' "$SOURCE_MODE" > "$OUT_DIR/.meta/source_mode"
printf '%s\n' "$REVIEW_KIND" > "$OUT_DIR/.meta/review_kind"
printf '%s\n' "$PR_NUM" > "$OUT_DIR/.meta/pr_num"
printf '%s\n' "$HEAD_SHA" > "$OUT_DIR/.meta/head_sha"
printf '%s\n' "$ALLOW_POST" > "$OUT_DIR/.meta/allow_post"

awk -v outdir="$OUT_DIR" -v mode="$SOURCE_MODE" '
function basename(p,   b) {
  b = p
  sub(/^.*\//, "", b)
  return b
}
function is_generated(p,   b) {
  b = basename(p)
  if (b ~ /^(go\.sum|package-lock\.json|pnpm-lock\.yaml|yarn\.lock|Cargo\.lock|composer\.lock|Gemfile\.lock)$/) return 1
  if (b ~ /(\.pb\.go|\.gen\.go|\.min\.js|\.min\.css|\.snap)$/) return 1
  if (p ~ /^(vendor|dist|node_modules|\.zig-cache|zig-out)\//) return 1
  return 0
}
function is_test(p,   b) {
  b = basename(p)
  if (b ~ /(_test\.(go|zig)$|^test_.*\.zig$|\.test\.[jt]sx?$|\.spec\.[jt]sx?$)/) return 1
  if (p ~ /(^tests?\/|\/tests?\/)/) return 1
  return 0
}
function is_non_code(p,   b) {
  b = basename(p)
  return (b ~ /\.(md|markdown|txt|rst|json|yaml|yml|toml|ini|csv|svg|html|css|xml|png|jpg|jpeg|gif|webp|ico|pdf|woff2?|ttf|otf|eot|wasm|bin|zip|tar|gz|zst)$/)
}
function record_sym(s, is_ctx) {
  if (length(s) < 4) return
  if (s !~ /^[A-Za-z_][A-Za-z0-9_]*$/) return
  if (s ~ /^(main|init|deinit|format|build|open|close|read|write|flush|next|free|lock|unlock|New|Run|Close|Error|String|ServeHTTP|Read|Write|Get|Set|List|Load|Save|Parse|Reset|Start|Stop|Wait|Done|Clone|Lock|Unlock|RLock|RUnlock|MarshalJSON|UnmarshalJSON|Test.*|Benchmark.*)$/) return
  if (is_ctx) {
    if (ctx_sym_n >= 4 || (s in file_seen_ctx)) return
    file_seen_ctx[s] = 1
    ctx_sym_n++
    ctx_syms[ctx_sym_n] = s
  } else {
    if (decl_sym_n >= 8 || (s in file_seen_decl)) return
    file_seen_decl[s] = 1
    decl_sym_n++
    decl_syms[decl_sym_n] = s
  }
}
function parse_decl_sym(line,   rest) {
  rest = substr(line, 2)
  sub(/^[[:space:]]+/, "", rest)
  if (rest ~ /^func[[:space:]]*\([^)]*\)[[:space:]]*[A-Za-z_][A-Za-z0-9_]*(\(|\[)/) {
    sub(/^func[[:space:]]*\([^)]*\)[[:space:]]*/, "", rest)
    sub(/[^A-Za-z0-9_].*/, "", rest)
    return rest
  } else if (rest ~ /^((pub|export)[[:space:]]+)?(inline[[:space:]]+)?(func|fn|def)[[:space:]]+[A-Za-z_][A-Za-z0-9_]*([[:space:]]|\(|\[|<)/) {
    sub(/^((pub|export)[[:space:]]+)?(inline[[:space:]]+)?(func|fn|def)[[:space:]]+/, "", rest)
    sub(/[^A-Za-z0-9_].*/, "", rest)
    return rest
  } else if (rest ~ /^(pub[[:space:]]+)?const[[:space:]]+[A-Za-z_][A-Za-z0-9_]*[[:space:]]*=[[:space:]]*((packed|extern)[[:space:]]+)?(struct|enum|union|error)([[:space:]]|\(|[{]|$)/) {
    sub(/^(pub[[:space:]]+)?const[[:space:]]+/, "", rest)
    sub(/[^A-Za-z0-9_].*/, "", rest)
    return rest
  } else if (rest ~ /^(pub[[:space:]]+)?(type|class|interface|struct|enum)[[:space:]]+[A-Za-z_][A-Za-z0-9_]*/) {
    sub(/^(pub[[:space:]]+)?(type|class|interface|struct|enum)[[:space:]]+/, "", rest)
    sub(/[^A-Za-z0-9_].*/, "", rest)
    return rest
  } else if (rest ~ /^export[[:space:]]+(async[[:space:]]+)?(function|class|interface|type)[[:space:]]+[A-Za-z_][A-Za-z0-9_]*/) {
    sub(/^export[[:space:]]+(async[[:space:]]+)?(function|class|interface|type)[[:space:]]+/, "", rest)
    sub(/[^A-Za-z0-9_].*/, "", rest)
    return rest
  }
  return ""
}
function extract_decl_sym(line, is_ctx,   s) {
  s = parse_decl_sym(line)
  if (s != "") record_sym(s, is_ctx)
}
function flush_file(   safe, patchfile, score, sz_bonus, si) {
  if (cur_path == "") return
  print cur_path >> (outdir "/changed_paths.txt")
  if (is_generated(cur_path) || (mode == "audit" && add_cnt == 0 && del_cnt == 0)) {
    skipped_count++
    printf "- `%s` (+%d/-%d)\n", cur_path, add_cnt, del_cnt >> (outdir "/skipped_generated.md")
    return
  }
  active_files++
  total_add += add_cnt
  total_del += del_cnt

  if (mode == "audit") {
    patchfile = cur_path
  } else {
    idx++
    safe = cur_path
    gsub(/[^A-Za-z0-9._-]/, "_", safe)
    if (length(safe) > 90) safe = substr(safe, length(safe) - 89)
    patchfile = sprintf("%s/patches/%03d-%s.patch", outdir, idx, safe)
    printf "%s", buf > patchfile
    close(patchfile)
  }

  score = 0
  if (!is_test(cur_path) && !is_non_code(cur_path)) score += 10
  if (guard_hits > 0) score += 30 + (guard_hits * 5)
  if (conc_hits > 0) score += 20
  if (sec_hits > 0) score += 20
  sz_bonus = int((add_cnt + del_cnt) / 16)
  if (sz_bonus > 25) sz_bonus = 25
  score += sz_bonus
  if (score > 99) score = 99

  for (si = 1; si <= decl_sym_n; si++) {
    printf "%03d\t%03d\t%s\n", score, si, decl_syms[si] >> (outdir "/changed_symbols_raw.tsv")
  }
  for (si = 1; si <= ctx_sym_n; si++) {
    if (!(ctx_syms[si] in file_seen_decl)) {
      printf "%03d\t%03d\t%s\n", score, 100 + si, ctx_syms[si] >> (outdir "/changed_symbols_raw.tsv")
    }
  }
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
  decl_sym_n = 0
  ctx_sym_n = 0
}
/^diff --git / {
  flush_file()
  line = $0
  sub(/^diff --git a\/.* b\//, "", line)
  cur_path = line
  buf = (mode == "audit") ? "" : ($0 "\n")
  in_hunk = 0
  add_cnt = 0
  del_cnt = 0
  guard_hits = 0
  conc_hits = 0
  sec_hits = 0
  hunk = ""
  pending_ctx_sym = ""
  decl_sym_n = 0
  ctx_sym_n = 0
  for (k in file_seen_decl) delete file_seen_decl[k]
  for (k in file_seen_ctx) delete file_seen_ctx[k]
  next
}
{
  if (cur_path == "") next
  if (mode != "audit") buf = buf $0 "\n"
  if ($0 ~ /^@@ /) {
    hunk = $0
    in_hunk = 1
    pending_ctx_sym = ""
    if (!is_test(cur_path) && !is_non_code(cur_path)) {
      ctx = $0
      sub(/^@@ [^@]+ @@[[:space:]]*/, "", ctx)
      if (ctx != "") pending_ctx_sym = parse_decl_sym("+" ctx)
    }
    next
  }
  if (!in_hunk) next
  ch = substr($0, 1, 1)
  if (ch == " ") {
    if (!is_test(cur_path) && !is_non_code(cur_path)) {
      cs = parse_decl_sym($0)
      if (cs != "") pending_ctx_sym = cs
    }
  } else if (ch == "+") {
    add_cnt++
    if (!is_non_code(cur_path)) {
      if (!is_test(cur_path)) {
        if (pending_ctx_sym != "") { record_sym(pending_ctx_sym, 1); pending_ctx_sym = "" }
        extract_decl_sym($0, 0)
      }
      if ($0 ~ /(go[[:space:]]+[A-Za-z_]|chan[[:space:]]|Mutex|RWMutex|RwLock|Condition|Semaphore|atomic\.|@atomic|@cmpxchg|WaitGroup|errgroup|Thread\.|Io\.Group|io\.(async|concurrent)|context\.With|select[[:space:]]*[{])/) conc_hits++
      if ($0 ~ /(exec\.Command|os\.Remove|filepath\.Join|http\.|sql\.|unsafe\.|tls\.|jwt|token|secret|password|chmod|@(ptrCast|alignCast|intCast|truncate|bitCast|intFromPtr|ptrFromInt)|allowzero|extern[[:space:]]|cImport|posix\.|mmap)/) sec_hits++
    }
  } else if (ch == "-") {
    del_cnt++
    if (!is_test(cur_path) && !is_non_code(cur_path)) {
      if (pending_ctx_sym != "") { record_sym(pending_ctx_sym, 1); pending_ctx_sym = "" }
      extract_decl_sym($0, 0)
      if ($0 ~ /(Lock\(|Unlock\(|RLock\(|RUnlock\(|\.lock\(|\.unlock\(|defer[[:space:]]|errdefer([[:space:]]|[{])|if[[:space:]]+err[[:space:]]*!=[[:space:]]*nil|[!=]=[[:space:]]*(nil|null)|orelse[[:space:]]|catch[[:space:]]|Close\(|Cancel\(|Rollback\(|\.close\(|\.deinit\(|\.free\(|\.release\(|ctx\.(Err|Done)\(|atomic\.|@atomic)/) {
        guard_hits++
        total_guards++
        if (total_guards <= 40) {
          printf "- `%s` (%s): `%s`\n", cur_path, hunk, substr($0, 2) >> (outdir "/deleted_guards.md")
        }
      }
    }
  }
}
END {
  flush_file()
  printf "%d\t%d\t%d\t%d\t%d\n", active_files, total_add, total_del, skipped_count, total_guards > (outdir "/stats.tsv")
}
' "$OUT_DIR/full.patch"

ACTIVE_FILES=0
TOTAL_ADD=0
TOTAL_DEL=0
SKIPPED_FILES=0
TOTAL_GUARDS=0
if [ -s "$OUT_DIR/stats.tsv" ]; then
  IFS=$'\t' read -r ACTIVE_FILES TOTAL_ADD TOTAL_DEL SKIPPED_FILES TOTAL_GUARDS < "$OUT_DIR/stats.tsv"
else
  echo "REVIEW_STATUS: SCRIPT_ERROR"
  echo "ERROR: Failed to parse diff statistics in ${OUT_DIR}/full.patch"
  exit 1
fi

if [ -f "$OUT_DIR/manifest_raw.tsv" ]; then
  sort -t$'\t' -k1,1nr "$OUT_DIR/manifest_raw.tsv" > "$OUT_DIR/manifest_sorted.tsv"
else
  : > "$OUT_DIR/manifest_sorted.tsv"
fi

# Round-robin across highest-risk files first (-k2,2n -k1,1nr) so early diff files cannot starve later ones.
if [ -f "$OUT_DIR/changed_symbols_raw.tsv" ]; then
  sort -t$'\t' -k2,2n -k1,1nr "$OUT_DIR/changed_symbols_raw.tsv" | awk -F'\t' '
    !seen[$3]++ { print $3; if (++n >= 20) exit }
  ' > "$OUT_DIR/changed_symbols.txt"
fi

# Grep against exact HEAD_SHA (not local checkout) and skip pure comments/imports.
BLAST_RADIUS_NOTE=""
if [ -s "$OUT_DIR/changed_symbols.txt" ] && [ -s "$OUT_DIR/changed_paths.txt" ]; then
  SYM_RE=$(paste -sd'|' "$OUT_DIR/changed_symbols.txt")
  CAN_GREP=0
  TREE_PREFIX=""
  if [ "$GREP_WORKTREE" -eq 1 ]; then
    CAN_GREP=1
  elif [ -n "$HEAD_SHA" ] && git cat-file -e "${HEAD_SHA}^{commit}" 2>/dev/null; then
    CAN_GREP=1
    TREE_PREFIX="${HEAD_SHA}:"
  else
    BLAST_RADIUS_NOTE="UNAVAILABLE (HEAD commit ${HEAD_SHA:-unknown} not in local git store; fetch before trusting local callers)"
  fi
  if [ "$CAN_GREP" -eq 1 ]; then
    {
      if [ -n "$TREE_PREFIX" ]; then
        git grep -n -I -w -E "$SYM_RE" "$HEAD_SHA" -- 2>/dev/null || true
      else
        git grep -n -I -w -E "$SYM_RE" -- 2>/dev/null || true
      fi
    } | awk -v cpaths="$OUT_DIR/changed_paths.txt" -v pfx="$TREE_PREFIX" '
    BEGIN {
      while ((getline p < cpaths) > 0) changed[p] = 1
      close(cpaths)
    }
    {
      line = $0
      if (pfx != "" && index(line, pfx) == 1) {
        line = substr(line, length(pfx) + 1)
      }
      sep1 = index(line, ":")
      if (sep1 == 0) next
      f = substr(line, 1, sep1 - 1)
      if (f in changed) next
      fb = f
      sub(/^.*\//, "", fb)
      if (fb ~ /^test_.*\.zig$/) next
      if (f ~ /(^vendor\/|^node_modules\/|^dist\/|^\.zig-cache\/|^zig-out\/|^tests?\/|\/tests?\/|_test\.(go|zig)$|\.test\.[jt]sx?$|\.spec\.[jt]sx?$|\.(md|markdown|txt|rst|json|yaml|yml|toml|ini|csv|svg|html|css|xml)$)/) next
      rest = substr(line, sep1 + 1)
      sep2 = index(rest, ":")
      if (sep2 == 0) next
      ln = substr(rest, 1, sep2 - 1)
      code = substr(rest, sep2 + 1)
      sub(/^[[:space:]]+/, "", code)
      if (code == "" || code ~ /^(\/\/|\/\*|\*([[:space:]]|$)|import([[:space:]]|\(|$))/) next
      if (code ~ /^#/ && code !~ /^#[[:space:]]*(define|if|elif|ifdef|ifndef)([[:space:]]|\()/) next
      if (length(code) > 120) code = substr(code, 1, 117) "..."
      per_file[f]++
      if (per_file[f] > 3) next
      total++
      if (total <= 35) printf "- `%s:%s`: `%s`\n", f, ln, code
    }
    ' > "$OUT_DIR/blast_radius.md" || true
  fi
fi

# Materialize @HEAD_SHA modified + 1-hop caller files into $OUT_DIR/head when WORKSPACE_DRIFT != NO
# so native read_file and code_map work directly without 10+ bash(git show) round-trips.
HEAD_SNAPSHOT_DIR=""
if [ "$SOURCE_MODE" != "audit" ] && [ "$WORKSPACE_DRIFT" != "NO" ] && [ -n "$HEAD_SHA" ] && git cat-file -e "${HEAD_SHA}^{commit}" 2>/dev/null; then
  {
    awk -F'\t' 'NR <= 60 { print $2 }' "$OUT_DIR/manifest_sorted.tsv" 2>/dev/null || true
    if [ -s "$OUT_DIR/blast_radius.md" ]; then
      sed -nE 's/^- `([^:`]+):[0-9]+`:.*/\1/p' "$OUT_DIR/blast_radius.md" 2>/dev/null || true
    fi
  } | awk 'NF > 0 && !seen[$0]++' > "$OUT_DIR/.meta/snap_cands.txt"

  if [ -s "$OUT_DIR/.meta/snap_cands.txt" ]; then
    tr '\n' '\0' < "$OUT_DIR/.meta/snap_cands.txt" | xargs -0 git -c core.quotePath=false ls-tree "$HEAD_SHA" -- 2>/dev/null | awk '$2 == "blob" { sub(/^[^\t]*\t/, ""); print }' > "$OUT_DIR/.meta/snap_blobs.txt" || true
    if [ -s "$OUT_DIR/.meta/snap_blobs.txt" ]; then
      mkdir -p "$OUT_DIR/head"
      if tr '\n' '\0' < "$OUT_DIR/.meta/snap_blobs.txt" | xargs -0 git -c core.quotePath=false archive "$HEAD_SHA" -- 2>/dev/null | tar -xf - -C "$OUT_DIR/head" 2>/dev/null; then
        HEAD_SNAPSHOT_DIR="$OUT_DIR/head"
      fi
    fi
  fi
fi

SNAP_MISSING=0
if [ "$SOURCE_MODE" = "audit" ]; then
  cp "$OUT_DIR/manifest_sorted.tsv" "$OUT_DIR/manifest.tsv"
else
  : > "$OUT_DIR/manifest.tsv"
  while IFS=$'\t' read -r sc cp pm pf; do
    [ -n "$cp" ] || continue
    hf="(deleted)"
    if [ "$WORKSPACE_DRIFT" = "NO" ]; then
      [ -f "$cp" ] && hf="$cp"
    elif [ -n "$HEAD_SNAPSHOT_DIR" ] && [ -f "${HEAD_SNAPSHOT_DIR}/${cp}" ]; then
      hf="${HEAD_SNAPSHOT_DIR}/${cp}"
    elif [ -n "$HEAD_SHA" ] && git cat-file -e "${HEAD_SHA}:${cp}" 2>/dev/null; then
      hf="git:${HEAD_SHA:0:8}:${cp}"
      SNAP_MISSING=$((SNAP_MISSING + 1))
    fi
    printf '%s\t%s\t%s\t%s\t%s\n' "$sc" "$cp" "$pm" "$pf" "$hf" >> "$OUT_DIR/manifest.tsv"
  done < "$OUT_DIR/manifest_sorted.tsv"
fi

# Pre-resolve local stdlib path(s) once (handles Zig 0.17+ ZON and pre-0.17 JSON) to avoid trial-and-error shell turns.
TOOLCHAIN_DIRS=""
if command -v zig >/dev/null 2>&1 && { [ -f "build.zig" ] || grep -Eq '\.zig$' "$OUT_DIR/changed_paths.txt" 2>/dev/null; }; then
  ZIG_STD=$(zig env 2>/dev/null | sed -nE 's/^[[:space:]]*[."]*std_dir[": =]+"([^"]+)".*/\1/p' | head -n 1 || true)
  if [ -n "$ZIG_STD" ] && [ -d "$ZIG_STD" ]; then
    TOOLCHAIN_DIRS="${TOOLCHAIN_DIRS:+$TOOLCHAIN_DIRS, }zig_std=${ZIG_STD}"
  fi
fi
if command -v go >/dev/null 2>&1 && { [ -f "go.mod" ] || grep -Eq '\.go$' "$OUT_DIR/changed_paths.txt" 2>/dev/null; }; then
  GO_ROOT=$(go env GOROOT 2>/dev/null || true)
  if [ -n "$GO_ROOT" ] && [ -d "$GO_ROOT/src" ]; then
    TOOLCHAIN_DIRS="${TOOLCHAIN_DIRS:+$TOOLCHAIN_DIRS, }go_std=${GO_ROOT}/src"
  fi
fi

extract_template "$REVIEW_KIND" > "$OUT_DIR/active_template.md" || true

{
  if [ "$SOURCE_MODE" = "audit" ]; then
    echo "=== MODULE AUDIT BRIEFING ==="
  else
    echo "=== PR REVIEW BRIEFING ==="
  fi
  echo "SOURCE_MODE: ${SOURCE_MODE}"
  echo "PR_TARGET: ${PR_NUM}"
  echo "PR_TITLE: ${PR_TITLE}"
  [ -n "$PR_URL" ] && echo "PR_URL: ${PR_URL}"
  echo "PR_STATE: ${PR_STATE} (draft=${IS_DRAFT})"
  echo "ROUND: ${REVIEW_KIND}${PREV_SHA:+ (prev_sha=${PREV_SHA:0:8})}"
  [ -n "$ROUND_HINT" ] && echo "ROUND_HINT: ${ROUND_HINT}"
  [ "$FINAL_GATE" -eq 1 ] && echo "FINAL_GATE: 1"
  echo "HEAD_SHA: ${HEAD_SHA}"
  [ -n "$BASE_REF" ] && echo "BASE_REF: ${BASE_REF} (${BASE_SHA:0:8})"
  echo "WORKSPACE_DRIFT: ${WORKSPACE_DRIFT}"
  [ -n "$HEAD_SNAPSHOT_DIR" ] && echo "HEAD_SNAPSHOT_DIR: ${HEAD_SNAPSHOT_DIR} (materialized @HEAD_SHA changed + 1-hop caller files; use read_file/code_map directly)"
  [ "$SNAP_MISSING" -gt 0 ] && echo "HEAD_SNAPSHOT_INCOMPLETE: ${SNAP_MISSING} files (manifest head_file entries prefixed with git: were not materialized; use git show ${HEAD_SHA}:<path>)"
  [ -n "$TOOLCHAIN_DIRS" ] && echo "TOOLCHAIN_STD_DIR: ${TOOLCHAIN_DIRS}"
  echo "ACTIVE_CHANGES: ${ACTIVE_FILES} files (+${TOTAL_ADD} / -${TOTAL_DEL}, skipped_generated=${SKIPPED_FILES})"
  echo "DELETED_GUARD_LINES: ${TOTAL_GUARDS}"
  echo "POST_TO_GITHUB: ${ALLOW_POST}"
  [ -n "$LEGACY_MODE_FLAG" ] && echo "NOTE: Deprecated flag(s) ignored in single-pass mode: ${LEGACY_MODE_FLAG}"
  [ -n "$FOCUS_NOTES" ] && echo "USER_FOCUS: ${FOCUS_NOTES}"
  [ -n "$BLAST_RADIUS_NOTE" ] && echo "BLAST_RADIUS_STATUS: ${BLAST_RADIUS_NOTE}"
  echo "DOSSIER_DIR: ${OUT_DIR}"
  echo "SCRIPTS_DIR: ${SCRIPT_DIR}"
  echo "SUMMARY_FILE: ${OUT_DIR}/meta_summary.md"
  [ -s "$OUT_DIR/last_review.md" ] && echo "PRIOR_REVIEW_FILE: ${OUT_DIR}/last_review.md"
  [ -s "$OUT_DIR/deleted_guards.md" ] && echo "DELETED_GUARDS_FILE: ${OUT_DIR}/deleted_guards.md"
  [ -s "$OUT_DIR/blast_radius.md" ] && echo "BLAST_RADIUS_FILE: ${OUT_DIR}/blast_radius.md"
  [ "$HAS_INCREMENTAL" -eq 1 ] && echo "INCREMENTAL_PATCH_FILE: ${OUT_DIR}/incremental.patch (${INCR_FILES} files, ${INCR_LINES} changed lines)"

  echo ""
  if [ "$SOURCE_MODE" = "audit" ]; then
    echo "--- EXISTING ISSUES SNAPSHOT (DEDUP CHECK) ---"
  else
    echo "--- CI CHECKS SNAPSHOT ---"
  fi
  head -n 20 "$OUT_DIR/checks.txt" 2>/dev/null || true

  echo ""
  if [ "$SOURCE_MODE" = "audit" ]; then
    echo "--- RISK-RANKED CHANGED FILES (score | path | +/- | target_file) ---"
  else
    echo "--- RISK-RANKED CHANGED FILES (score | path | +/- | patch_file | head_file) ---"
  fi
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

  if [ -s "$OUT_DIR/blast_radius.md" ]; then
    echo ""
    echo "--- 1-HOP EXTERNAL CALLERS AT PR HEAD (SIDE-EFFECT SEAMS) ---"
    cat "$OUT_DIR/blast_radius.md"
  fi
} > "$OUT_DIR/briefing_head.txt"

cat "$OUT_DIR/briefing_head.txt"

# Bound total stdout (briefing_head + inline patch/context + active template) under 22KB so bash's offload never truncates it.
TOTAL_MAX_BYTES="${PREP_PR_MAX_BYTES:-22528}"
HEAD_BYTES=$(wc -c < "$OUT_DIR/briefing_head.txt" | tr -d ' ')
TMPL_BUDGET=0
if [ "${PREP_PR_BATCH_CHILD:-0}" -eq 0 ] && [ -s "$OUT_DIR/active_template.md" ]; then
  TMPL_BUDGET=$(( $(wc -c < "$OUT_DIR/active_template.md" | tr -d ' ') + 110 ))
fi
INLINE_BUDGET=$((TOTAL_MAX_BYTES - HEAD_BYTES - TMPL_BUDGET - 128))
if [ "$INLINE_BUDGET" -lt 0 ]; then
  INLINE_BUDGET=0
fi

build_patch_bundles() {
  mkdir -p "$OUT_DIR/bundles"
  awk -F'\t' -v bdir="$OUT_DIR/bundles" '
  BEGIN {
    max_b = 45056
    max_l = 1100
    b_idx = 0
    cur_b = 0
    cur_l = 0
    cur_f = 0
    cur_out = ""
    cur_names = ""
  }
  function flush_b() {
    if (cur_out == "") return
    close(cur_out)
    printf "- `%s` (%dB, %d lines, %d files: %s)\n", cur_out, cur_b, cur_l, cur_f, cur_names
    cur_out = ""
    cur_b = 0
    cur_l = 0
    cur_f = 0
    cur_names = ""
  }
  {
    cp = $2
    pf = $4
    if (pf == "") next
    fb = 0
    fl = 0
    content = ""
    while ((getline line < pf) > 0) {
      content = content line "\n"
      fb += length(line) + 1
      fl++
    }
    close(pf)
    if (fb == 0) next
    if (fb > max_b || fl > max_l) {
      flush_b()
      printf "- `%s` (%dB, %d lines — single large diff; read with read_file start_line/end_line)\n", pf, fb, fl
      next
    }
    if (cur_out != "" && (cur_b + fb > max_b || cur_l + fl > max_l)) {
      flush_b()
    }
    if (cur_out == "") {
      b_idx++
      cur_out = sprintf("%s/bundle_%02d.patch", bdir, b_idx)
    }
    printf "%s", content > cur_out
    cur_b += fb
    cur_l += fl
    cur_f++
    if (cur_f <= 4) {
      cur_names = (cur_names == "") ? cp : (cur_names ", " cp)
    } else if (cur_f == 5) {
      cur_names = cur_names ", ..."
    }
  }
  END {
    flush_b()
  }
  ' "$OUT_DIR/manifest.tsv" > "$OUT_DIR/bundle_index.md"
}

try_emit_fast_context() {
  local used_bytes="$1"
  local rem=$((INLINE_BUDGET - used_bytes - 220))
  [ "${PREP_PR_BATCH_CHILD:-0}" -eq 0 ] || return 0
  [ "$rem" -gt 512 ] || return 0
  [ "$ACTIVE_FILES" -ge 1 ] && [ "$ACTIVE_FILES" -le 3 ] || return 0
  [ "$((TOTAL_ADD + TOTAL_DEL))" -le 160 ] || return 0

  local fc="$OUT_DIR/fast_context.txt"
  : > "$fc"
  {
    echo "=== PR SUMMARY (${OUT_DIR}/meta_summary.md) ==="
    cat "$OUT_DIR/meta_summary.md"
    if [ "$REVIEW_KIND" = "REREVIEW" ] && [ -s "$OUT_DIR/last_review.md" ]; then
      echo ""
      echo "=== PRIOR REVIEW (${OUT_DIR}/last_review.md) ==="
      cat "$OUT_DIR/last_review.md"
    fi
  } >> "$fc"

  local sc="" cp="" pm="" pf="" hf="" lc=0
  while IFS=$'\t' read -r sc cp pm pf hf; do
    [ -n "$cp" ] || continue
    case "$hf" in
      "(deleted)") continue ;;
      git:*) rm -f "$fc"; return 0 ;;
    esac
    if [ ! -f "$hf" ]; then
      rm -f "$fc"
      return 0
    fi
    lc=$(wc -l < "$hf" | tr -d ' ')
    if [ "${lc:-9999}" -gt 400 ]; then
      rm -f "$fc"
      return 0
    fi
    {
      echo ""
      echo "=== @HEAD_SHA SOURCE: ${cp} (${lc} lines) ==="
      awk '{ printf "%4d\t%s\n", NR, $0 }' "$hf"
    } >> "$fc"
  done < "$OUT_DIR/manifest.tsv"

  local fb
  fb=$(wc -c < "$fc" | tr -d ' ')
  if [ "${fb:-999999}" -le "$rem" ]; then
    echo ""
    echo "FAST_PATH: CONTEXT_COMPLETE (summary, patches, full @HEAD_SHA sources, and 1-hop callers are all inline; skip Step 2 file reads unless verifying an external/stdlib symbol)"
    echo "--- INLINE CONTEXT (SUMMARY & @HEAD SOURCES) ---"
    cat "$fc"
    echo "--- END INLINE CONTEXT ---"
  fi
}

INLINE_BYTES=0
if [ "$SOURCE_MODE" = "audit" ]; then
  echo ""
  echo "INLINE_PATCH: AUDIT_MODE (${ACTIVE_FILES} active files, ${TOTAL_ADD} lines; read top risk-ranked target_file paths in manifest.tsv via parallel native read_file calls)"
elif [ "$REVIEW_KIND" = "REREVIEW" ] && [ "$HAS_INCREMENTAL" -eq 1 ] && [ "$FINAL_GATE" -eq 0 ]; then
  INLINE_BYTES=$(wc -c < "$OUT_DIR/incremental.patch" | tr -d ' ')
  if [ "${INLINE_BYTES:-0}" -eq 0 ]; then
    echo ""
    echo "INLINE_PATCH: NONE (no active non-generated diff bytes)"
  elif [ "${INLINE_BYTES:-0}" -le "$INLINE_BUDGET" ]; then
    echo ""
    echo "--- INLINE PATCH ---"
    cat "$OUT_DIR/incremental.patch"
    echo "--- END INLINE PATCH ---"
    try_emit_fast_context "$INLINE_BYTES"
  else
    echo ""
    echo "INLINE_PATCH: OMITTED (${INLINE_BYTES} bytes > remaining budget ${INLINE_BUDGET}; read ${OUT_DIR}/incremental.patch via native read_file with line_numbers=false)"
  fi
else
  while IFS=$'\t' read -r _ _ _ pf _; do
    [ -f "$pf" ] || continue
    sz=$(wc -c < "$pf" | tr -d ' ')
    INLINE_BYTES=$((INLINE_BYTES + sz))
  done < "$OUT_DIR/manifest.tsv"
  if [ "${INLINE_BYTES:-0}" -eq 0 ]; then
    echo ""
    echo "INLINE_PATCH: NONE (no active non-generated diff bytes)"
  elif [ "${INLINE_BYTES:-0}" -le "$INLINE_BUDGET" ]; then
    echo ""
    echo "--- INLINE PATCH ---"
    while IFS=$'\t' read -r _ _ _ pf _; do
      [ -f "$pf" ] && cat "$pf"
    done < "$OUT_DIR/manifest.tsv"
    echo "--- END INLINE PATCH ---"
    try_emit_fast_context "$INLINE_BYTES"
  else
    build_patch_bundles
    echo ""
    echo "INLINE_PATCH: OMITTED (${INLINE_BYTES} bytes > remaining budget ${INLINE_BUDGET}; read top bundle(s) below via parallel native read_file with line_numbers=false — NEVER concatenate >50KB inside run_code)"
    if [ -s "$OUT_DIR/bundle_index.md" ]; then
      echo "--- OFFLOAD-SAFE PATCH BUNDLES (<=44KB / <=1100 lines each) ---"
      cat "$OUT_DIR/bundle_index.md"
    fi
  fi
fi

if [ "${PREP_PR_BATCH_CHILD:-0}" -eq 0 ] && [ -s "$OUT_DIR/active_template.md" ]; then
  echo ""
  echo "--- ACTIVE REPORT TEMPLATE (USE DIRECTLY; DO NOT READ templates.md) ---"
  cat "$OUT_DIR/active_template.md"
fi
