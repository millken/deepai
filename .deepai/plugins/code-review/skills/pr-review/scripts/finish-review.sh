#!/usr/bin/env bash
set -euo pipefail

if [ "$#" -lt 1 ] || [ -z "${1:-}" ]; then
  echo "ERROR: usage: finish-review.sh <DOSSIER_DIR> [--post|--no-post|--publish-saved]" >&2
  exit 1
fi

DOSSIER_DIR="$1"
shift

POST_OVERRIDE=""
PUBLISH_SAVED=0
for arg in "$@"; do
  case "$arg" in
    --publish-saved)
      PUBLISH_SAVED=1
      POST_OVERRIDE="1"
      ;;
    --post|--comment) POST_OVERRIDE="1" ;;
    --no-post|--no-comment) POST_OVERRIDE="0" ;;
    *)
      echo "ERROR: unknown flag '$arg' (expected --post, --no-post, or --publish-saved)" >&2
      exit 1
      ;;
  esac
done

if [ ! -d "$DOSSIER_DIR" ]; then
  echo "ERROR: DOSSIER_DIR '$DOSSIER_DIR' does not exist" >&2
  exit 1
fi

if [ "$PUBLISH_SAVED" -eq 0 ]; then
  if [ -t 0 ]; then
    echo "ERROR: pipe report markdown via stdin, or pass --publish-saved to post an existing last_review.md" >&2
    exit 1
  fi
  TMP_REVIEW="${DOSSIER_DIR}/last_review.md.tmp.$$"
  cat > "$TMP_REVIEW"
  if [ ! -s "$TMP_REVIEW" ]; then
    rm -f "$TMP_REVIEW"
    echo "ERROR: empty report on stdin (pipe report markdown via heredoc, or pass --publish-saved)" >&2
    exit 1
  fi
  mv "$TMP_REVIEW" "${DOSSIER_DIR}/last_review.md"
elif [ ! -s "${DOSSIER_DIR}/last_review.md" ]; then
  echo "ERROR: ${DOSSIER_DIR}/last_review.md is missing or empty; nothing to publish" >&2
  exit 1
fi

read_meta() {
  local f="${DOSSIER_DIR}/.meta/$1"
  if [ -f "$f" ]; then
    IFS= read -r val < "$f" || true
    printf '%s' "$val"
  fi
}

REPO_ROOT=$(read_meta repo_root)
if [ -z "$REPO_ROOT" ]; then
  REPO_ROOT=$(git rev-parse --show-toplevel 2>/dev/null || pwd)
fi
SOURCE_MODE=$(read_meta source_mode)
REVIEW_KIND=$(read_meta review_kind)
PR_NUM=$(read_meta pr_num)
HEAD_SHA=$(read_meta head_sha)
ALLOW_POST=$(read_meta allow_post)

if [ "$PUBLISH_SAVED" -eq 0 ] && [ -n "$HEAD_SHA" ] && [ -d "${DOSSIER_DIR}/.meta" ]; then
  printf '%s\n' "$HEAD_SHA" > "${DOSSIER_DIR}/.meta/review_sha"
fi

if [ -d "${DOSSIER_DIR}/wt" ]; then
  git -C "$REPO_ROOT" worktree remove --force "${DOSSIER_DIR}/wt" >/dev/null 2>&1 || rm -rf "${DOSSIER_DIR}/wt"
  git -C "$REPO_ROOT" worktree prune >/dev/null 2>&1 || true
fi

echo "SAVED_REVIEW: ${DOSSIER_DIR}/last_review.md ($(wc -c < "${DOSSIER_DIR}/last_review.md" | tr -d ' ') bytes)"

DO_POST="${ALLOW_POST:-0}"
if [ -n "$POST_OVERRIDE" ]; then
  DO_POST="$POST_OVERRIDE"
fi

POST_STATUS="LOCAL_ONLY"
if [ "$DO_POST" = "1" ]; then
  if [ "$SOURCE_MODE" != "gh" ] || [ -z "$PR_NUM" ]; then
    POST_STATUS="SKIPPED (SOURCE_MODE='${SOURCE_MODE:-unknown}', PR_NUM='${PR_NUM:-}')"
  else
    COMMENT_URL=$(cd "$REPO_ROOT" && gh pr comment "$PR_NUM" --body-file "${DOSSIER_DIR}/last_review.md")
    echo "PUBLISHED_COMMENT_URL: ${COMMENT_URL}"
    POST_STATUS=""
  fi
fi

if [ "$REVIEW_KIND" != "AUDIT" ]; then
  CHECKPOINT_SHA="$HEAD_SHA"
  if [ "$PUBLISH_SAVED" -eq 1 ]; then
    CHECKPOINT_SHA=$(read_meta review_sha)
  fi
  if [ -n "$CHECKPOINT_SHA" ]; then
    printf '%s\n' "$CHECKPOINT_SHA" > "${DOSSIER_DIR}/last_head_sha"
    echo "SAVED_HEAD_SHA: ${CHECKPOINT_SHA}"
  elif [ -z "$HEAD_SHA" ]; then
    echo "WARN: .meta/head_sha missing; last_head_sha not updated (re-run prep-pr.sh)" >&2
  else
    echo "WARN: .meta/review_sha missing; last_head_sha not updated (saved review predates latest prep-pr.sh)" >&2
  fi
fi

if [ -n "$POST_STATUS" ]; then
  echo "POST_STATUS: ${POST_STATUS}"
fi
