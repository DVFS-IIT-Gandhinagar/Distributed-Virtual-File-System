# Trash and restore

A user moves files to the trash, lists them, restores them with their content intact, or empties the trash for good.

## Sub-features

- `trash` moves an item out of its folder.
- `show-trash` lists trashed items.
- `restore` puts an item back.
- `clear-trash` deletes everything in the trash permanently.
- `trash-guard` blocks `cd .trash`.

## How to get to it (user POV)

- At `dvfs>`: `trash`, `show_trash`, `restore`, `clear_trash`.

## Driving it with dvfs_verify

Preconditions: an empty trash. A new user has one.

Run `python $V drive trash`.

- **Trash.** `trash keep.txt` prints `Moved 'keep.txt' to trash`. `ls` no longer lists it and `show_trash` does.
- **Guard.** `cd .trash` prints `access denied: use show_trash to view trash contents`.
- **Restore.** `restore keep.txt` prints `Restored 'keep.txt'`, and `read keep.txt` prints the original text.
- **Empty.** `clear_trash` prints `Permanently deleted 1 entr(y/ies) from trash`. `show_trash` then prints `(trash is empty)`.
- **Proof.** On the fileserver's disk the file sits in `.trash/` while trashed, and the cleared file no longer exists.

## Gotchas

- Non-empty folders need `trash -r`.
- The journey restores to the top folder only. Restoring into a subfolder is not driven.
- The original location is kept only in the fileserver's memory, so restoring after a fileserver restart is a different case and is not driven.
