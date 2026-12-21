package audit

import (
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

func openRegular(path string, forLock bool) (*os.File, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	access := uint32(windows.GENERIC_READ)
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE)
	creation := uint32(windows.OPEN_EXISTING)
	if forLock {
		access |= windows.GENERIC_WRITE
		creation = windows.OPEN_ALWAYS
	} else {
		share |= windows.FILE_SHARE_DELETE
	}
	h, err := windows.CreateFile(name, access, share, nil, creation, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return nil, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil ||
		info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY) != 0 {
		_ = windows.CloseHandle(h)
		return nil, errNotRegular
	}
	return os.NewFile(uintptr(h), path), nil
}

func lockFile(path string) (func(), error) {
	f, err := openRegular(path, true)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	var offset windows.Overlapped
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &offset); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, &offset)
		_ = f.Close()
	}, nil
}

func privateTemp(dir string) (*os.File, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	// Windows ignores Unix permission bits. Set a protected DACL at file
	// creation so the temporary file does not inherit a broader ACL.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return nil, err
	}
	attrs := windows.SecurityAttributes{SecurityDescriptor: sd}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	for range 8 {
		path := filepath.Join(dir, ".signer-audit-"+rand.Text()+".tmp")
		name, err := windows.UTF16PtrFromString(path)
		if err != nil {
			return nil, err
		}
		h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, &attrs, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return os.NewFile(uintptr(h), path), nil
	}
	return nil, os.ErrExist
}

func replaceFile(from, to string) (bool, error) {
	oldName, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return false, err
	}
	newName, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return false, err
	}
	// Do not allow a copy-and-delete fallback. Both names are in the same
	// directory, and the move itself must reach disk before success.
	err = windows.MoveFileEx(oldName, newName, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
	return err == nil, err
}
