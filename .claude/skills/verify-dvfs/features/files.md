# Work with files and folders

A user creates folders, uploads files, lists and reads them, downloads them back unchanged, and deletes them.

## Sub-features

- `mkdir-cd` creates a folder and moves into it.
- `create` makes an empty file.
- `upload` stores a local file, in 4 MB chunks when large.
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
- **Proof.** `big.bin` on the fileserver's disk equals the original, `note.txt` is gone from disk, and a second sign-in lists the same state.

## Gotchas

- `ls` shows the client's cached view. Only a new session or `refresh` proves what the server holds.
- `upload` takes one path without spaces. Relative paths start from the client's working directory.
- Uploads fail with `fileserver storage limit reached` when the disk has under 20 GiB free. `doctor` checks this.
