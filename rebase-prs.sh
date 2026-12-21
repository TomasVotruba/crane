#!/usr/bin/env bash
# Rebase open pull-requests of an author on their target branch, on GitHub, skipping conflicts
# Usage: ./rebase-prs.sh <author>
set -euo pipefail

cd "$(dirname "$0")"
AUTHOR="${1:?Usage: $0 <author>}"

# no_rebase and merge_only from preferences.json, plus codeigniter4 - its commits must carry my SSH signature
SKIP=$(jq -r 'to_entries[] | select(.value.no_rebase or .value.merge_only) | .key' preferences.json; echo "codeigniter4/CodeIgniter4")

PRS=$(gh api graphql --paginate -f q="is:pr is:open archived:false author:$AUTHOR" -f query='
query($q: String!, $endCursor: String) {
  search(query: $q, type: ISSUE, first: 100, after: $endCursor) {
    pageInfo { hasNextPage endCursor }
    nodes { ... on PullRequest {
      id url mergeable baseRefName headRefName
      repository { nameWithOwner }
      headRepositoryOwner { login }
    } }
  }
}' --jq '.data.search.nodes[] | [.id, .url, .mergeable, .baseRefName, .headRefName, .repository.nameWithOwner, .headRepositoryOwner.login] | @tsv')

rebase() {
    IFS=$'\t' read -r id url mergeable base head repo owner <<< "$1"
    if grep -qxiF "$repo" <<< "$SKIP"; then echo -e "skipped\t$repo\t$url\tno rebase preference"; return; fi
    if [ "$mergeable" = "CONFLICTING" ]; then echo -e "conflict\t$repo\t$url"; return; fi

    behind=$(gh api "repos/$repo/compare/$base...$owner:$head" --jq .behind_by 2>/dev/null || echo "?")
    if [ "$behind" = "0" ]; then echo -e "up-to-date\t$repo\t$url"; return; fi

    if error=$(gh api graphql -f id="$id" -f query='mutation($id: ID!) {
        updatePullRequestBranch(input: {pullRequestId: $id, updateMethod: REBASE}) { pullRequest { url } }
    }' 2>&1 > /dev/null); then
        echo -e "rebased\t$repo\t$url\t$behind commits behind $base"
    else
        echo -e "failed\t$repo\t$url\t$(tail -1 <<< "$error" | sed 's/^gh: //' | cut -c1-120)"
    fi
}
export -f rebase
export SKIP

[ -z "$PRS" ] && { echo "No open pull-requests by $AUTHOR"; exit 0; }
RESULTS=$(xargs -d '\n' -P "$(nproc)" -I{} bash -c 'rebase "$1"' _ {} <<< "$PRS" | sort)

for status in rebased conflict failed skipped up-to-date; do
    rows=$(grep -P "^$status\t" <<< "$RESULTS" || true)
    [ -z "$rows" ] && continue
    echo "== $status: $(wc -l <<< "$rows")"
    [ "$status" = "up-to-date" ] && continue
    cut -f2- <<< "$rows" | column -t -s $'\t' | sed 's/^/  /'
done

echo
echo "Rebased $(grep -cP '^rebased\t' <<< "$RESULTS" || true) of $(wc -l <<< "$PRS") open pull-requests in $(grep -P '^rebased\t' <<< "$RESULTS" | cut -f2 | sort -u | grep -c . || true) projects"
