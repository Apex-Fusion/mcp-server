package audit

import (
	"os"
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

func tryFileLock(f *os.File) (func(), error) {
	h := windows.Handle(f.Fd())
	var offset windows.Overlapped
	err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset)
	if err == windows.ERROR_LOCK_VIOLATION {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, &offset)
		_ = f.Close()
	}, nil
}

func privateTemp(path string) (*os.File, error) {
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
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, &attrs, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

func replaceFile(from, to string, overwrite bool) (bool, error) {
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
	flags := uint32(windows.MOVEFILE_WRITE_THROUGH)
	if overwrite {
		flags |= windows.MOVEFILE_REPLACE_EXISTING
	}
	err = windows.MoveFileEx(oldName, newName, flags)
	return err == nil, err
}
