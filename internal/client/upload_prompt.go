package client

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"github.com/chzyer/readline"
)

type conflictChoice int

const (
	choiceCancel conflictChoice = iota
	choiceReplace
	choiceKeepBoth
)

// upload uploads a local file or folder. If its name is taken in the current folder, the flags
// decide what happens, and without a flag the user does.
func (h *CobraHandler) upload(localPath string, replace, keepBoth bool) error {
	info, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("error getting local file info: %v", err)
	}
	// Ask the server, not the cache: someone else may have just added the name.
	files, err := h.cacheHandler.client.ListFiles()
	if err != nil {
		return err
	}
	existing := make(map[string]*FileInfo, len(files))
	for _, f := range files {
		existing[f.Name] = f
	}

	name, err := uploadName(localPath)
	if err != nil {
		return err
	}
	if old := existing[name]; old != nil {
		newName := unusedName(name, info.IsDir(), existing)
		sameKind := info.IsDir() == (old.Type == domain.InodeTypeDirectory)
		if replace && !sameKind {
			return fmt.Errorf("cannot replace '%s': only one of the two is a folder", name)
		}
		choice := choiceReplace
		switch {
		case keepBoth:
			choice = choiceKeepBoth
		case !replace:
			choice, err = h.askAboutConflict(old, newName, sameKind)
			if err != nil {
				return err
			}
		}
		switch choice {
		case choiceKeepBoth:
			name = newName
		case choiceCancel:
			fmt.Println("Upload cancelled")
			return nil
		}
	}

	fmt.Printf("Uploading '%s'...\n", localPath)
	if err := h.cacheHandler.Upload(localPath, name); err != nil {
		return err
	}
	if name != filepath.Base(localPath) {
		fmt.Printf("'%s' uploaded successfully as '%s'\n", localPath, name)
	} else {
		fmt.Printf("'%s' uploaded successfully\n", localPath)
	}
	return nil
}

func (h *CobraHandler) askAboutConflict(old *FileInfo, newName string, canReplace bool) (conflictChoice, error) {
	question := "Choose k or c: "
	if old.Type == domain.InodeTypeDirectory {
		fmt.Printf("A folder called '%s' already exists here.\n", old.Name)
	} else {
		fmt.Printf("A file called '%s' (%d bytes) already exists here.\n", old.Name, old.Size)
	}
	if canReplace {
		question = "Choose r, k or c: "
		if old.Type == domain.InodeTypeDirectory {
			fmt.Println("  r  Merge: replace files that have the same name, keep the others")
		} else {
			fmt.Println("  r  Replace: the old version cannot be restored")
		}
	}
	fmt.Printf("  k  Keep both: upload as '%s'\n", newName)
	fmt.Println("  c  Cancel")

	for {
		answer, err := h.ask(question)
		if err != nil {
			if errors.Is(err, readline.ErrInterrupt) || errors.Is(err, io.EOF) {
				return choiceCancel, nil
			}
			return choiceCancel, err
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "r", "replace", "merge":
			if canReplace {
				return choiceReplace, nil
			}
		case "k", "keep", "keep both":
			return choiceKeepBoth, nil
		case "c", "cancel":
			return choiceCancel, nil
		}
	}
}

// askOnPrompt reads an answer in place of a command, and keeps it out of the command history.
func (h *CobraHandler) askOnPrompt(question string) (string, error) {
	prompt := h.rl.Config.Prompt
	h.rl.SetPrompt(question)
	h.rl.HistoryDisable()
	defer func() {
		h.rl.HistoryEnable()
		h.rl.SetPrompt(prompt)
	}()
	return h.rl.Readline()
}

// unusedName returns name with the first free number added: report(1).pdf. There is no space
// before the number because the shell splits commands on spaces.
func unusedName(name string, isDir bool, existing map[string]*FileInfo) string {
	stem, ext := name, ""
	if !isDir {
		ext = filepath.Ext(name)
		stem = strings.TrimSuffix(name, ext)
		if stem == "" { // .bashrc has no extension
			stem, ext = name, ""
		}
	}
	for n := 1; ; n++ {
		candidate := fmt.Sprintf("%s(%d)%s", stem, n, ext)
		if existing[candidate] == nil {
			return candidate
		}
	}
}
