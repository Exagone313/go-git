package dotgit

import (
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"runtime"

	"github.com/go-git/go-billy/v6"

	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/utils/ioutil"
)

func (d *DotGit) setRef(fileName, content string, old *plumbing.Reference) (err error) {
	if billy.CapabilityCheck(d.fs, billy.ReadAndWriteCapability) {
		return d.setRefRwfs(fileName, content, old)
	}

	return d.setRefNorwfs(fileName, content, old)
}

// setRefRwfs replaces the file of a reference in one step, so that a reader
// finds either the old value or the new one, and never an empty file. A crash
// leaves one of them too.
func (d *DotGit) setRefRwfs(fileName, content string, old *plumbing.Reference) (err error) {
	loose, lock, err := d.lockRef(fileName, old)
	if err != nil {
		return err
	}
	// The lock ends when the file is closed, after the new value is in place.
	if lock != nil {
		defer ioutil.CheckClose(lock, &err)
	}

	if err := d.checkReference(loose, old); err != nil {
		return err
	}
	return d.replaceRef(loose, fileName, content)
}

// lockRef locks what holds the current value of a reference against other
// writers: its loose file, or packed-refs when there is none and the value must
// be checked. The lock is nil when there is nothing to protect.
func (d *DotGit) lockRef(fileName string, old *plumbing.Reference) (loose, lock billy.File, err error) {
	for {
		f, err := d.fs.OpenFile(fileName, os.O_RDWR, 0o666)
		if err == nil {
			current, err := d.lockIfCurrent(f, fileName)
			if err != nil {
				return nil, nil, errors.Join(err, f.Close())
			}
			if current {
				return f, f, nil
			}
			// Another writer replaced or removed the file in the meantime.
			if err := f.Close(); err != nil {
				return nil, nil, err
			}
			continue
		}
		if !os.IsNotExist(err) {
			return nil, nil, err
		}
		if old == nil {
			return nil, nil, nil
		}

		packed, err := d.openAndLockPackedRefs(false)
		if err != nil || packed == nil {
			return nil, nil, err
		}
		_, err = d.fs.Stat(fileName)
		if os.IsNotExist(err) {
			return nil, packed, nil
		}
		// Another writer created the file in the meantime.
		if err := errors.Join(err, packed.Close()); err != nil {
			return nil, nil, err
		}
	}
}

// lockIfCurrent locks an open file, then reports whether it still is the one
// with this name.
func (d *DotGit) lockIfCurrent(f billy.File, fileName string) (bool, error) {
	if locker, ok := f.(billy.Locker); ok {
		if err := locker.Lock(); err != nil {
			return false, err
		}
	}
	locked, err := f.Stat()
	if err != nil {
		return false, err
	}
	named, err := d.fs.Stat(fileName)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil && sameFile(locked, named), err
}

// replaceRef writes a reference to a temporary file, and renames it. The loose
// file is the one to replace, or nil.
func (d *DotGit) replaceRef(loose billy.File, fileName, content string) (err error) {
	// The temporary file must be on the same filesystem as the reference, but
	// outside refs, where it would look like a reference.
	fs := d.fs
	if repository, ok := fs.(*RepositoryFilesystem); ok {
		fs = repository.mapToRepositoryFsByPath(fileName)
	}
	tmpName := fmt.Sprintf("%s%016x", tmpRefPrefix, rand.Uint64())
	tmp, err := fs.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = fs.Remove(tmpName)
		}
	}()

	_, err = tmp.Write([]byte(content))
	if syncer, ok := tmp.(billy.Syncer); ok && err == nil {
		err = syncer.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if loose != nil {
		if err = keepMode(fs, fileName, tmpName); err != nil {
			return err
		}
	}

	err = fs.Rename(tmpName, fileName)
	if err == nil || !errors.Is(err, billy.ErrNotSupported) && runtime.GOOS != "windows" {
		return err
	}
	// Windows does not rename over an open file, and some filesystems do not
	// rename at all.
	_ = fs.Remove(tmpName)
	return d.overwriteRef(loose, fileName, content)
}

// keepMode gives a new file the permissions of the one it replaces, such as
// those of a repository shared by a group.
func keepMode(fs billy.Filesystem, replaced, name string) error {
	chmod, ok := fs.(billy.Chmod)
	if !ok {
		return nil
	}
	before, err := fs.Stat(replaced)
	if err != nil {
		return err
	}
	after, err := fs.Stat(name)
	if err != nil || before.Mode().Perm() == after.Mode().Perm() {
		return err
	}
	if err := chmod.Chmod(name, before.Mode().Perm()); !errors.Is(err, billy.ErrNotSupported) {
		return err
	}
	return nil
}

func (d *DotGit) overwriteRef(loose billy.File, fileName, content string) (err error) {
	if loose == nil {
		loose, err = d.fs.OpenFile(fileName, os.O_WRONLY|os.O_CREATE, 0o666)
		if err != nil {
			return err
		}
		defer ioutil.CheckClose(loose, &err)
	}
	if _, err := loose.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := loose.Truncate(0); err != nil {
		return err
	}
	_, err = loose.Write([]byte(content))
	return err
}

// There are some filesystems that don't support opening files in RDWD mode.
// In these filesystems the standard SetRef function can not be used as it
// reads the reference file to check that it's not modified before updating it.
//
// This version of the function writes the reference without extra checks
// making it compatible with these simple filesystems. This is usually not
// a problem as they should be accessed by only one process at a time.
func (d *DotGit) setRefNorwfs(fileName, content string, old *plumbing.Reference) error {
	_, err := d.fs.Stat(fileName)
	if err == nil && old != nil {
		fRead, err := d.fs.Open(fileName)
		if err != nil {
			return err
		}

		ref, err := d.readReferenceFrom(fRead, old.Name().String())
		_ = fRead.Close()

		if err != nil {
			return err
		}

		if ref.Hash() != old.Hash() {
			return fmt.Errorf("reference has changed concurrently")
		}
	}

	f, err := d.fs.Create(fileName)
	if err != nil {
		return err
	}

	defer func() { _ = f.Close() }()

	_, err = f.Write([]byte(content))
	return err
}
