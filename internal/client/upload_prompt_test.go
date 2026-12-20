package client

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/DVFS-IIT-Gandhinagar/Distributed-Virtual-File-System/internal/domain"
	"github.com/chzyer/readline"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// serverFiles returns every file on the server as path -> content.
func serverFiles(t *testing.T, c *Client) map[string]string {
	t.Helper()
	got := map[string]string{}
	var walk func(dir *domain.FID, prefix string)
	walk = func(dir *domain.FID, prefix string) {
		files, err := c.ListFilesAt(dir)
		require.NoError(t, err)
		for _, f := range files {
			if f.Type == domain.InodeTypeDirectory {
				walk(f.FID, prefix+f.Name+"/")
				continue
			}
			out := t.TempDir()
			require.NoError(t, c.downloadFileInternalAs(dir, f.Name, out, "f"))
			data, err := os.ReadFile(filepath.Join(out, "f"))
			require.NoError(t, err)
			got[prefix+f.Name] = string(data)
		}
	}
	walk(c.rootFID, "")
	return got
}

func TestUploadCommand_NameTaken(t *testing.T) {
	before := map[string]string{"a.txt": "old", "dir/same.txt": "old", "dir/other.txt": "other"}
	with := func(changes map[string]string) map[string]string {
		want := map[string]string{}
		for _, m := range []map[string]string{before, changes} {
			for k, v := range m {
				want[k] = v
			}
		}
		return want
	}
	tests := []struct {
		name    string
		line    string   // LOCAL/ is the folder with the new versions
		answers []string // "^C" and "EOF" stand for the keys
		want    map[string]string
		wantErr string
	}{
		{"replace", "upload LOCAL/a.txt", []string{"r"}, with(map[string]string{"a.txt": "new"}), ""},
		{"keep both", "upload LOCAL/a.txt", []string{"k"}, with(map[string]string{"a(1).txt": "new"}), ""},
		{"cancel", "upload LOCAL/a.txt", []string{"c"}, before, ""},
		{"ctrl-c cancels", "upload LOCAL/a.txt", []string{"^C"}, before, ""},
		{"end of input cancels", "upload LOCAL/a.txt", []string{"EOF"}, before, ""},
		{"asks again until the answer is clear", "upload LOCAL/a.txt", []string{"", "y", " R "}, with(map[string]string{"a.txt": "new"}), ""},
		{"replace flag", "upload LOCAL/a.txt --replace", nil, with(map[string]string{"a.txt": "new"}), ""},
		{"keep-both flag", "upload --keep-both LOCAL/a.txt", nil, with(map[string]string{"a(1).txt": "new"}), ""},
		{"both flags", "upload LOCAL/a.txt --replace --keep-both", nil, before, "none of the others can be"},
		{"free name does not ask", "upload LOCAL/free.txt", nil, with(map[string]string{"free.txt": "new"}), ""},
		{"merge a folder", "upload LOCAL/dir", []string{"r"}, with(map[string]string{"dir/same.txt": "new"}), ""},
		{"keep both folders", "upload LOCAL/dir", []string{"k"}, with(map[string]string{"dir(1)/same.txt": "new"}), ""},
		{"a file cannot replace a folder", "upload LOCAL/x/dir", []string{"r", "k"}, with(map[string]string{"dir(1)": "new"}), ""},
		{"nor with the flag", "upload LOCAL/x/dir --replace", nil, before, "only one of the two is a folder"},
		{"missing local file does not ask", "upload LOCAL/x/a.txt", nil, before, "local file info"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsAddr, _, cleanup := startTestFileServerGRPC(t, "")
			defer cleanup()
			c := connectTestClient(t, "alice", "alice", fsAddr)
			seed := func(root string, files map[string]string) {
				for path, content := range files {
					full := filepath.Join(root, path)
					require.NoError(t, os.MkdirAll(filepath.Dir(full), 0755))
					require.NoError(t, os.WriteFile(full, []byte(content), 0644))
				}
			}
			remote, local := t.TempDir(), t.TempDir()
			seed(remote, before)
			seed(local, map[string]string{"a.txt": "new", "free.txt": "new", "dir/same.txt": "new", "x/dir": "new"})

			h := NewCobraHandler(NewCacheHandler(c, c.rootFID))
			// Uploaded behind the cache's back: the question must not depend on a fresh cache.
			for _, name := range []string{"a.txt", "dir"} {
				_, err := c.Upload(filepath.Join(remote, name))
				require.NoError(t, err)
			}
			answers := tt.answers
			h.ask = func(string) (string, error) {
				require.NotEmpty(t, answers, "asked more often than expected")
				answer := answers[0]
				answers = answers[1:]
				switch answer {
				case "^C":
					return "", readline.ErrInterrupt
				case "EOF":
					return "", io.EOF
				}
				return answer, nil
			}

			err := h.execute(strings.ReplaceAll(tt.line, "LOCAL", filepath.ToSlash(local)))
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Empty(t, answers, "answers not asked for")
			assert.Equal(t, tt.want, serverFiles(t, c))
		})
	}
}

func TestUnusedName(t *testing.T) {
	existing := map[string]*FileInfo{"a(1).txt": {}, "a(2).txt": {}}
	for _, tt := range []struct {
		name  string
		isDir bool
		want  string
	}{
		{"a.txt", false, "a(3).txt"},
		{"README", false, "README(1)"},
		{".bashrc", false, ".bashrc(1)"},
		{"v1.2", true, "v1.2(1)"},
	} {
		assert.Equal(t, tt.want, unusedName(tt.name, tt.isDir, existing))
	}
}

// "." and ".." are not names, so they upload under the folder's real name, as any other path does.
// The client's own cache, kept in the folder it started in, is not part of that folder's files.
func TestUploadCommand_DotUploadsTheFolderByName(t *testing.T) {
	for _, line := range []string{"upload .", "upload ./", "upload sub/.."} {
		t.Run(line, func(t *testing.T) {
			fsAddr, _, cleanup := startTestFileServerGRPC(t, "")
			defer cleanup()
			c := connectTestClient(t, "alice", "alice", fsAddr)
			project := filepath.Join(t.TempDir(), "project")
			require.NoError(t, os.MkdirAll(filepath.Join(project, "sub"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(project, "notes.txt"), []byte("hi"), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(project, "sub", "x.txt"), []byte("x"), 0644))
			for _, cache := range []string{filepath.Join(project, CacheDir), filepath.Join(project, "sub", ".cache")} {
				require.NoError(t, os.MkdirAll(cache, 0755))
				require.NoError(t, os.WriteFile(filepath.Join(cache, "c"), []byte("cached"), 0644))
			}
			t.Chdir(project)

			h := NewCobraHandler(NewCacheHandler(c, c.rootFID))
			h.ask = func(string) (string, error) { t.Fatal("nothing is taken, so nothing to ask"); return "", nil }
			require.NoError(t, h.execute(line))
			assert.Equal(t, map[string]string{
				"project/notes.txt": "hi", "project/sub/x.txt": "x", "project/sub/.cache/c": "cached",
			}, serverFiles(t, c))
		})
	}
}

func TestUploadName(t *testing.T) {
	root := filepath.VolumeName(t.TempDir()) + string(filepath.Separator)
	_, err := uploadName(root)
	assert.ErrorContains(t, err, "root")

	name, err := uploadName(filepath.Join(t.TempDir(), "photos") + string(filepath.Separator))
	require.NoError(t, err)
	assert.Equal(t, "photos", name)
}
