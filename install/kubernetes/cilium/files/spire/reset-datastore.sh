# SPDX-License-Identifier: Apache-2.0
set -eu

# The pre-upgrade hook only arms the existing claim. Only the replacement
# server's first init container may unlink SQLite, after the old pod is gone.
if [ "$3" = reset ] && [ "$POD_NAME" != spire-server-0 ]; then exit 0; fi
cd "$1"
ticket=".cilium-spire-ha-$2"
db=datastore.sqlite3
die() { echo "$*" >&2; exit 1; }

if [ -d "$ticket.done" ] && [ ! -L "$ticket.done" ]; then
    exit 0
fi
[ ! -e "$ticket.done" ] && [ ! -L "$ticket.done" ] || die "Unexpected SPIRE reset receipt"
case "$3" in
    rollback)
        die "Cannot roll back to an unfinished SPIRE datastore transition. Use a new Helm upgrade."
        ;;
    arm)
        [ -f "$db" ] && [ ! -L "$db" ] || die "Expected the legacy SQLite database on the server-0 claim"
        [ "$(dd if="$db" bs=15 count=1 2>/dev/null)" = "SQLite format 3" ] || die "Not a SQLite database"
        # mkdir also prevents overwriting an unrelated file or following a link.
        if [ -d "$ticket" ] && [ ! -L "$ticket" ]; then
            [ -f "$ticket/inode" ] && [ ! -L "$ticket/inode" ] && [ "$(cat "$ticket/inode")" = "$(stat -c '%i' "$db")" ] ||
                die "Incomplete or stale SPIRE reset authorization"
            exit 0
        fi
        mkdir "$ticket"
        stat -c '%i' "$db" > "$ticket/inode"
        exit 0
        ;;
    reset) ;;
    *) die "Unknown SPIRE migration operation" ;;
esac

[ -d "$ticket" ] && [ ! -L "$ticket" ] && [ -f "$ticket/inode" ] && [ ! -L "$ticket/inode" ] ||
    die "Missing pre-upgrade authorization on the legacy server-0 claim"
for file in "$db" "$db-wal" "$db-shm" "$db-journal"; do
    [ ! -L "$file" ] && { [ ! -e "$file" ] || [ -f "$file" ]; } ||
        die "Refusing unexpected SQLite file type: $file"
done
if [ -f "$db" ]; then
    [ "$(stat -c '%i' "$db")" = "$(cat "$ticket/inode")" ] || die "Legacy SQLite database was replaced"
elif [ -e "$db-wal" ] || [ -e "$db-shm" ] || [ -e "$db-journal" ]; then
    die "Missing authorized database with unexpected SQLite companion files"
fi
# Remove the main file last so a retry can finish an interrupted reset.
rm -f "$db-wal" "$db-shm" "$db-journal" "$db"
sync
mv "$ticket" "$ticket.done"
sync
echo "Reset legacy server-0 SQLite datastore for SPIRE HA"
