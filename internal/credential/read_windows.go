package credential

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Path preserves the existing Recovery file in place. Other references use
// separate, pre-provisioned DPAPI files in the same user's tool directory.
func Path(ref string) string {
	base := os.Getenv("LOCALAPPDATA")
	if !Valid(ref) || !filepath.IsAbs(base) {
		return ""
	}
	if ref == "sjtu-pan-recovery" {
		return filepath.Join(base, "SJTU-Pan-Tools", "Recovery", "Recovery.dpapi")
	}
	return filepath.Join(base, "SJTU-Pan-Tools", "Credentials", ref+".dpapi")
}

func read(_ context.Context, ref string) (string, string, error) {
	name := Path(ref)
	path, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return "", "", unavailable
	}
	// Inspect and read the same file without following a reparse point.
	h, err := windows.CreateFile(path, windows.GENERIC_READ, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return "", "", unavailable
	}
	file := os.NewFile(uintptr(h), name)
	defer file.Close()
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil || info.NumberOfLinks != 1 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return "", "", unavailable
	}
	sealed, err := io.ReadAll(file)
	if err != nil || len(sealed) == 0 {
		return "", "", unavailable
	}
	in := windows.DataBlob{Size: uint32(len(sealed)), Data: &sealed[0]}
	var out windows.DataBlob
	if windows.CryptUnprotectData(&in, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out) != nil {
		return "", "", unavailable
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	raw := unsafe.Slice(out.Data, out.Size)
	defer clear(raw)

	// The original script split Convert.ToHexString(raw) in two for the
	// binary profile. Case matters because the hex strings are crypt inputs.
	if len(raw) == 64 {
		return fmt.Sprintf("%X", raw[:32]), fmt.Sprintf("%X", raw[32:]), nil
	}
	var profile struct {
		Format, Password, Password2 string
	}
	if json.Unmarshal(raw, &profile) != nil || profile.Format != "SJTU-Recovery-rclone-manual-v1" {
		return "", "", unavailable
	}
	return profile.Password, profile.Password2, nil
}
