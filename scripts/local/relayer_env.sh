# Prepare the relayer env file for the local Cosmos scripts. Source this after
# cd'ing to the repository root, then call: prepare_relayer_env <file>
#
# relayer/.env is git-ignored; relayer/.env.example is the tracked sample.
# prepare_relayer_env
#   - checks the sample for a stash that followed the rename. A stash or autostash
#     taken across the commit that stopped tracking relayer/.env re-applies the
#     stashed relayer/.env edits, keys included, to the sample:
#       * conflicted (the edits touch a line the sample changed, as every devnet
#         run's COSMOS_PRIVATE_KEY does; git keeps the stash): it stops and prints
#           git checkout HEAD -- relayer/.env.example
#           git show 'stash@{0}:relayer/.env' > relayer/.env
#         then `git stash drop` once relayer/.env is right;
#       * applied cleanly: it warns and prints
#           cp relayer/.env.example relayer/.env && git checkout -- relayer/.env.example
#   - copies the sample to <file> when <file> is missing;
#   - otherwise names the sample's variables that <file> lacks: a copy made
#     earlier does not receive variables added to the sample later.
# It never edits an existing <file>.

RELAYER_ENV_SAMPLE=relayer/.env.example

prepare_relayer_env() {
    local file=$1 rc=0 name missing=""

    # Outside a repository git diff falls back to --no-index and fails, so ask
    # only inside one.
    if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
        if [ -n "$(git ls-files -u -- "$RELAYER_ENV_SAMPLE")" ]; then
            printf '[relayer_env] ERROR: %s has merge conflicts, most likely a stashed relayer/.env. Move it back with:\n' \
                "$RELAYER_ENV_SAMPLE" >&2
            printf '[relayer_env]   git checkout HEAD -- %s\n' "$RELAYER_ENV_SAMPLE" >&2
            printf "[relayer_env]   git show 'stash@{0}:relayer/.env' > relayer/.env   # check it, then: git stash drop\n" >&2
            return 1
        fi
        git diff --quiet HEAD -- "$RELAYER_ENV_SAMPLE" 2>/dev/null || rc=$?
    fi
    if [ "$rc" -eq 1 ]; then
        printf '[relayer_env] WARNING: %s has local changes. If they are your relayer/.env, moved there by a stash, restore it with:\n' \
            "$RELAYER_ENV_SAMPLE" >&2
        printf '[relayer_env]   cp %s relayer/.env && git checkout -- %s\n' \
            "$RELAYER_ENV_SAMPLE" "$RELAYER_ENV_SAMPLE" >&2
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
        printf '[relayer_env] NOTE: %s lacks variables that %s sets:%s\n' \
            "$file" "$RELAYER_ENV_SAMPLE" "$missing" >&2
    fi
}
