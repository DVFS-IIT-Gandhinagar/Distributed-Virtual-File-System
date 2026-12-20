# Work with files and folders

A user creates folders, uploads files, lists and reads them, downloads them back unchanged, and deletes them.

## Sub-features

- `mkdir-cd` creates a folder and moves into it.
- `create` makes an empty file.
- `upload` stores a local file, in 4 MB chunks when large.
- `reupload` replaces a file, and keeps the old version if the upload is cut off.
- `empty-upload` stores a file with no bytes.
- `quota` refuses uploads that do not fit, and every change while over quota.
- `name-taken` asks whether to replace, keep both or cancel when the name is already used.
- `ls-read` lists entries and prints a file.
- `download` writes a copy to `./Download/`.
- `delete` removes a file permanently, without the trash.

## How to get to it (user POV)

- At `dvfs>`: `mkdir`, `cd`, `create`, `upload`, `ls`, `read`, `download`, `delete`.

## Driving it with dvfs_verify

Preconditions: baseline only.

Run `python $V drive files`.

- **Make a folder.** `mkdir docs` prints `Directory 'docs' created successfully`. After `cd docs`, `pwd` contains `mydrive/docs`.
- **Add files.** `create empty.txt`, `upload note.txt` and `upload big.bin` (about 9 MB, three chunks) each print a success line. `ls` shows the exact sizes.
- **Read.** `read note.txt` prints the uploaded text.
- **Download.** `download big.bin` writes `Download/big.bin` with bytes equal to the original.
- **Delete.** `delete note.txt` prints `Successfully deleted 'note.txt'`. Reading it again prints `Error:`.
- **Replace.** `python $V drive reupload` uploads a shorter `note.txt` over a longer one, then kills the client in the middle of replacing `thesis.bin` with 1 GB. The original is still there and no partial data is left on disk.
- **Empty file.** `python $V drive empty-upload` uploads `zero.txt` with no bytes, as a new file and over an older version. The fileserver keeps running.
- **Name taken.** `python $V drive name-taken` answers `Choose r, k or c:` in each way, also with Ctrl+C and while a notice arrives. Keep both stores `plan(1).txt`.
- **Quota.** `python $V drive quota` writes `quota_config.json`, restarts the fileserver, and uploads against 10 MB and then 5 MB. Over quota, uploads print `Free up space first` until `clear_trash`.
- **Proof.** `big.bin` on the fileserver's disk equals the original, `note.txt` is gone from disk, and a second sign-in lists the same state.

## Gotchas

- `ls` shows the client's cached view. Only a new session or `refresh` proves what the server holds.
- `upload` over an existing name stops at a question. Pass `--replace` or `--keep-both` to `repl` and `client.run`, which wait for the `dvfs>` prompt.
- `upload` takes one path without spaces. Relative paths start from the client's working directory.
- Uploads fail with `fileserver storage limit reached` when the disk has under 20 GiB free. `doctor` checks this.
