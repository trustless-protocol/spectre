# shellcheck shell=bash
# Prepare the relayer env file for the local Cosmos scripts. Source this after
# cd'ing to the repository root, then call: prepare_relayer_env <file>
#
# relayer/.env is git-ignored; relayer/.env.example is the tracked sample. A stash
# or autostash taken across the commit that stopped tracking relayer/.env
# re-applies the stashed relayer/.env edits, keys included, in one of three ways.
# prepare_relayer_env checks for each before it copies anything:
#   * relayer/.env is in the index again. Once the sample differs enough from the
#     old file, git no longer pairs the two as a rename and the stash restores
#     relayer/.env itself, as a conflict (`git add -f` gets there too). It stops
#     and prints `git rm --cached relayer/.env`, which keeps the file.
#   * The sample has merge conflicts: the edits touch a line the sample changed,
#     as every devnet run's COSMOS_PRIVATE_KEY does, and git keeps the stash. It
#     stops and prints the stash entries that changed relayer/.env, with the
#     commands that restore relayer/.env from the one the operator picks.
#   * The sample has clean local changes. It warns: the edits are in the sample,
#     and a <file> copied from it now holds them too, so putting the sample back
#     (`git checkout -- relayer/.env.example`) is all that is left.
# Then it copies the sample to <file> when <file> is missing, and otherwise names
# the sample's variables that <file> lacks: a copy made earlier does not receive
# variables added to the sample later. It never edits an existing <file>.

RELAYER_ENV_SAMPLE=relayer/.env.example

relayer_env_say() {
    printf '[relayer_env] %s\n' "$@" >&2
}

# Stash entries whose relayer/.env differs from the commit they were taken on,
# one "<ref>  <subject>" per line. The stash list is shared by every worktree.
relayer_env_stash_entries() {
    local ref subject
    git stash list --format='%gd %gs' 2>/dev/null | while IFS=' ' read -r ref subject; do
        if git cat-file -e "$ref:relayer/.env" 2>/dev/null &&
            ! git diff --quiet "$ref^1" "$ref" -- relayer/.env 2>/dev/null; then
            printf '%s  %s\n' "$ref" "$subject"
        fi
    done
}

prepare_relayer_env() {
    local file=$1 rc=0 name missing="" entries line

    if [ ! -f "$RELAYER_ENV_SAMPLE" ]; then
        relayer_env_say "ERROR: $RELAYER_ENV_SAMPLE is missing. Restore it with:" \
            "  git checkout -- $RELAYER_ENV_SAMPLE"
        return 1
    fi

    # Outside a repository git diff falls back to --no-index and fails, so ask
    # only inside one.
    if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
        if [ -n "$(git ls-files -- relayer/.env)" ]; then
            relayer_env_say "ERROR: relayer/.env is tracked again (a stash re-applied it, or git add -f)." \
                "Untrack it; the file stays:" \
                "  git rm --cached relayer/.env" \
                "If git kept the stash, drop it once relayer/.env is right (git stash list)."
            return 1
        fi
        if [ -n "$(git ls-files -u -- "$RELAYER_ENV_SAMPLE")" ]; then
            entries=$(relayer_env_stash_entries) || true
            relayer_env_say "ERROR: $RELAYER_ENV_SAMPLE has merge conflicts, most likely a stashed relayer/.env." \
                "Stash entries that changed relayer/.env (other worktrees share this list):"
            if [ -n "$entries" ]; then
                while IFS= read -r line; do relayer_env_say "  $line"; done <<<"$entries"
            else
                relayer_env_say "  (none found; look in git stash list)"
            fi
            relayer_env_say "Pick yours as <entry>, then:" \
                "  git checkout HEAD -- $RELAYER_ENV_SAMPLE" \
                "  (umask 077; git show '<entry>:relayer/.env' > relayer/.env.restore) && mv relayer/.env.restore relayer/.env" \
                "  git stash drop '<entry>'   # once relayer/.env is right"
            return 1
        fi
        git diff --quiet HEAD -- "$RELAYER_ENV_SAMPLE" 2>/dev/null || rc=$?
    fi
    if [ "$rc" -eq 1 ]; then
        if [ -f "$file" ]; then
            relayer_env_say "WARNING: $RELAYER_ENV_SAMPLE has local changes (git diff $RELAYER_ENV_SAMPLE)." \
                "If they are your relayer/.env, moved there by a stash, and $file lacks them, copy them over." \
                "Then put the sample back: git checkout -- $RELAYER_ENV_SAMPLE"
        else
            relayer_env_say "WARNING: $RELAYER_ENV_SAMPLE has local changes; $file is copied from it below, so it holds them too." \
                "If they are your relayer/.env, moved there by a stash, put the sample back: git checkout -- $RELAYER_ENV_SAMPLE"
        fi
    fi

    if [ ! -f "$file" ]; then
        mkdir -p "$(dirname "$file")"
        cp "$RELAYER_ENV_SAMPLE" "$file"
        echo "Created $file from $RELAYER_ENV_SAMPLE"
        return 0
    fi

    while IFS= read -r name; do
        grep -Eq "^(export[[:space:]]+)?${name}=" "$file" || missing="$missing $name"
    done < <(sed -n 's/^\([A-Z_][A-Z0-9_]*\)=.*/\1/p' "$RELAYER_ENV_SAMPLE")
    if [ -n "$missing" ]; then
        relayer_env_say "NOTE: $file lacks variables that $RELAYER_ENV_SAMPLE sets:$missing"
    fi
}
