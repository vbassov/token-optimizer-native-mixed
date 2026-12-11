package quality

// col_tail_index_windows.go: transcript_stream.needs_resume(path) / status(path)
// (transcript_stream.py:25-65, 157-163): whether a transcript over LARGE_BYTES
// is still only partly in transcript-index.db. It is a read of the index row
// (plus _connect's idempotent CREATE TABLE IF NOT EXISTS), so a large
// transcript that is fully indexed and unchanged no longer hands off; reading
// its records (parse, walk, scan) still does.

import (
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

// colTSFileIDInfo is FILE_ID_INFO.
type colTSFileIDInfo struct {
	VolumeSerialNumber uint64
	FileID             [16]byte
}

// ColTSIdentities lists f'{VERSION}:{st_dev}:{st_ino}' for the file as each
// CPython os.stat path reports it on Windows: the 32-bit volume serial and
// 64-bit file index of GetFileInformationByHandle, or the 64-bit serial and
// 128-bit id of FILE_ID_INFO / GetFileInformationByName. All name this same
// file, so a stored identity equal to any of them is the same file.
func ColTSIdentities(path string) ([]string, bool) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, false
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return nil, false
	}
	defer windows.CloseHandle(h)
	var bh windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &bh); err != nil {
		return nil, false
	}
	index := uint64(bh.FileIndexHigh)<<32 | uint64(bh.FileIndexLow)
	devs := []string{strconv.FormatUint(uint64(bh.VolumeSerialNumber), 10)}
	inos := []string{strconv.FormatUint(index, 10)}
	var fi colTSFileIDInfo
	if windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&fi)), uint32(unsafe.Sizeof(fi))) == nil {
		devs = append(devs, strconv.FormatUint(fi.VolumeSerialNumber, 10))
		lo, hi := uint64(0), uint64(0)
		for i := 7; i >= 0; i-- {
			lo = lo<<8 | uint64(fi.FileID[i])
			hi = hi<<8 | uint64(fi.FileID[i+8])
		}
		inos = append(inos, colTSUint128(hi, lo))
	}
	var out []string
	for _, d := range devs {
		for _, i := range inos {
			out = append(out, "2:"+d+":"+i)
		}
	}
	return out, true
}

// ColTSStatIdentity is (st_dev, st_ino) of os.stat(path) as CPython 3.12+
// reports them on Windows (decimal): the 64-bit serial and 128-bit id of
// FILE_ID_INFO, else the 32-bit serial and 64-bit index.
func ColTSStatIdentity(path string) (dev, ino string, ok bool) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", "", false
	}
	h, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", "", false
	}
	defer windows.CloseHandle(h)
	var bh windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &bh); err != nil {
		return "", "", false
	}
	dev = strconv.FormatUint(uint64(bh.VolumeSerialNumber), 10)
	ino = strconv.FormatUint(uint64(bh.FileIndexHigh)<<32|uint64(bh.FileIndexLow), 10)
	var fi colTSFileIDInfo
	if windows.GetFileInformationByHandleEx(h, windows.FileIdInfo, (*byte)(unsafe.Pointer(&fi)), uint32(unsafe.Sizeof(fi))) == nil {
		dev = strconv.FormatUint(fi.VolumeSerialNumber, 10)
		lo, hi := uint64(0), uint64(0)
		for i := 7; i >= 0; i-- {
			lo = lo<<8 | uint64(fi.FileID[i])
			hi = hi<<8 | uint64(fi.FileID[i+8])
		}
		if lo != 0 || hi != 0 {
			ino = colTSUint128(hi, lo)
		}
	}
	return dev, ino, true
}

// colTSUint128 is the decimal of hi<<64 | lo.
func colTSUint128(hi, lo uint64) string {
	if hi == 0 {
		return strconv.FormatUint(lo, 10)
	}
	var digits []byte
	for hi != 0 || lo != 0 {
		// divide (hi, lo) by 10
		qh := hi / 10
		r := hi % 10
		// (r<<64 | lo) / 10 without overflow: split lo into two 32-bit halves
		cur := r<<32 | lo>>32
		q1 := cur / 10
		r = cur % 10
		cur = r<<32 | lo&0xffffffff
		q2 := cur / 10
		r = cur % 10
		hi, lo = qh, q1<<32|q2
		digits = append(digits, byte('0'+r))
	}
	for i, j := 0, len(digits)-1; i < j; i, j = i+1, j-1 {
		digits[i], digits[j] = digits[j], digits[i]
	}
	return string(digits)
}
