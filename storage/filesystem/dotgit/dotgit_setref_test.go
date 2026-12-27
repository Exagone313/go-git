package dotgit

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-billy/v6/memfs"
	"github.com/go-git/go-billy/v6/osfs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/storage"
)

const setRefName = plumbing.ReferenceName("refs/heads/main")

func numberedRef(n int) *plumbing.Reference {
	return plumbing.NewHashReference(setRefName, plumbing.NewHash(fmt.Sprintf("%040x", n)))
}

func skipWithoutAtomicRename(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a file that is open cannot be replaced")
	}
}

func TestReadDuringSetRef(t *testing.T) {
	t.Parallel()
	skipWithoutAtomicRename(t)
	for _, packed := range []bool{false, true} {
		t.Run(fmt.Sprintf("packed %v", packed), func(t *testing.T) {
			t.Parallel()
			fs := osfs.New(t.TempDir())
			writer, reader := New(fs), New(fs)
			require.NoError(t, writer.SetRef(plumbing.NewSymbolicReference(plumbing.HEAD, setRefName), nil))
			require.NoError(t, writer.SetRef(numberedRef(1), nil))
			if packed {
				require.NoError(t, writer.PackRefs())
			}
			require.NoError(t, writer.SetRef(numberedRef(2), nil))

			done := make(chan struct{})
			go func() {
				defer close(done)
				for i := range 1000 {
					assert.NoError(t, writer.SetRef(numberedRef(3+i%2), nil))
					assert.NoError(t, writer.SetRef(plumbing.NewSymbolicReference(plumbing.HEAD, setRefName), nil))
				}
			}()
			for running := true; running; {
				select {
				case <-done:
					running = false
				default:
				}
				refs, err := reader.Refs()
				require.NoError(t, err)
				require.Len(t, refs, 2)
				ref, err := reader.Ref(setRefName)
				require.NoError(t, err)
				require.NotEqual(t, numberedRef(1).Hash(), ref.Hash(), "read a replaced value")
			}
		})
	}
}

// Only one of the writers that expect the same value may succeed.
func TestConcurrentCheckedSetRef(t *testing.T) {
	t.Parallel()
	skipWithoutAtomicRename(t)
	for _, packed := range []bool{false, true} {
		t.Run(fmt.Sprintf("packed %v", packed), func(t *testing.T) {
			t.Parallel()
			fs := osfs.New(t.TempDir())
			const writers, rounds = 8, 30
			for round := range rounds {
				require.NoError(t, New(fs).SetRef(numberedRef(0xffff), nil))
				if packed {
					require.NoError(t, New(fs).PackRefs())
				}
				// Each success replaces a value that nobody else replaced.
				var mu sync.Mutex
				replaced := map[plumbing.Hash]int{}
				var group sync.WaitGroup
				for w := range writers {
					group.Go(func() {
						d := New(fs)
						for i := range 5 {
							old, err := d.Ref(setRefName)
							if !assert.NoError(t, err) {
								return
							}
							err = d.SetRef(numberedRef(1+round*1000+w*10+i), old)
							if err != nil {
								assert.ErrorIs(t, err, storage.ErrReferenceHasChanged)
								continue
							}
							mu.Lock()
							replaced[old.Hash()]++
							mu.Unlock()
						}
					})
				}
				group.Wait()
				require.NotEmpty(t, replaced)
				for hash, times := range replaced {
					require.Equal(t, 1, times, "%s was replaced %d times", hash, times)
				}
			}
		})
	}
}

func TestRefusedSetRefLeavesNothing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d := New(osfs.New(dir))
	require.ErrorIs(t, d.SetRef(numberedRef(2), numberedRef(1)), plumbing.ErrReferenceNotFound)
	require.NoError(t, d.SetRef(plumbing.NewHashReference("refs/heads/other", numberedRef(1).Hash()), nil))
	require.NoError(t, d.PackRefs())
	require.ErrorIs(t, d.SetRef(numberedRef(2), numberedRef(1)), plumbing.ErrReferenceNotFound)
	require.NoFileExists(t, filepath.Join(dir, "refs", "heads", "main"))

	require.NoError(t, d.SetRef(numberedRef(1), nil))
	require.ErrorIs(t, d.SetRef(numberedRef(3), numberedRef(2)), storage.ErrReferenceHasChanged)
	// A reference cannot replace a folder of references.
	require.Error(t, d.SetRef(plumbing.NewHashReference("refs/heads", numberedRef(1).Hash()), nil))
	refs, err := d.Refs()
	require.NoError(t, err)
	require.Len(t, refs, 2)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	for _, entry := range entries {
		require.False(t, strings.HasPrefix(entry.Name(), tmpRefPrefix), entry.Name())
	}
}

// What an interrupted write leaves behind is ignored.
func TestSetRefAfterCrash(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	d := New(osfs.New(dir))
	require.NoError(t, d.SetRef(numberedRef(1), nil))
	require.NoError(t, os.WriteFile(filepath.Join(dir, tmpRefPrefix+"0123456789abcdef"), nil, 0o600))
	require.NoError(t, d.SetRef(numberedRef(2), numberedRef(1)))
	refs, err := d.Refs()
	require.NoError(t, err)
	require.Equal(t, []*plumbing.Reference{numberedRef(2)}, refs)
}

func TestSetRefKeepsMode(t *testing.T) {
	t.Parallel()
	skipWithoutAtomicRename(t)
	dir := t.TempDir()
	name := filepath.Join(dir, "refs", "heads", "main")
	d := New(osfs.New(dir))
	require.NoError(t, d.SetRef(numberedRef(1), nil))
	require.NoError(t, os.Chmod(name, 0o660))
	require.NoError(t, d.SetRef(numberedRef(2), nil))
	info, err := os.Stat(name)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o660), info.Mode().Perm())
}

// A linked worktree has its own HEAD, and shares the branches.
func TestSetRefInWorktree(t *testing.T) {
	t.Parallel()
	own, common := t.TempDir(), t.TempDir()
	d := New(NewRepositoryFilesystem(osfs.New(own), osfs.New(common)))
	for n := range 2 {
		require.NoError(t, d.SetRef(numberedRef(n+1), nil))
		require.NoError(t, d.SetRef(plumbing.NewSymbolicReference(plumbing.HEAD, setRefName), nil))
	}
	require.FileExists(t, filepath.Join(own, "HEAD"))
	require.NoFileExists(t, filepath.Join(own, "refs", "heads", "main"))
	content, err := os.ReadFile(filepath.Join(common, "refs", "heads", "main"))
	require.NoError(t, err)
	require.Equal(t, numberedRef(2).Hash().String()+"\n", string(content))
}

type noRenameFS struct{ billy.Filesystem }

func (noRenameFS) Rename(string, string) error { return billy.ErrNotSupported }

func TestSetRefOnOtherFilesystems(t *testing.T) {
	t.Parallel()
	for name, fs := range map[string]billy.Filesystem{
		"memory":    memfs.New(),
		"no rename": noRenameFS{osfs.New(t.TempDir())},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := New(fs)
			require.NoError(t, d.SetRef(plumbing.NewSymbolicReference(setRefName, "refs/heads/a-longer-name-than-a-hash-xxxxxxxxxxxxxxxx"), nil))
			require.NoError(t, d.SetRef(numberedRef(1), nil))
			require.NoError(t, d.SetRef(numberedRef(2), numberedRef(1)))
			ref, err := d.Ref(setRefName)
			require.NoError(t, err)
			require.Equal(t, numberedRef(2), ref)
			info, err := fs.Stat(setRefName.String())
			require.NoError(t, err)
			if name == "memory" && runtime.GOOS != "windows" {
				require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
			}
			entries, err := fs.ReadDir("")
			require.NoError(t, err)
			require.Len(t, entries, 1)
		})
	}
}
