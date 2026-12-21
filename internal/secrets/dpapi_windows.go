//go:build windows

// Author: xiaolicheng
package secrets

import (
	"errors"
	"syscall"
	"unsafe"
)

var (
	modCrypt32             = syscall.NewLazyDLL("crypt32.dll")
	procCryptProtectData   = modCrypt32.NewProc("CryptProtectData")
	procCryptUnprotectData = modCrypt32.NewProc("CryptUnprotectData")

	modKernel32Vault = syscall.NewLazyDLL("kernel32.dll")
	procLocalFree    = modKernel32Vault.NewProc("LocalFree")
)

const cryptProtectUIForbidden = 0x1

var dpapiEntropy = []byte("persona-lark-studio-dpapi-v1")

type dataBlob struct {
	cbData uint32
	pbData *byte
}

func bytesToBlob(b []byte) *dataBlob {
	if len(b) == 0 {
		return &dataBlob{}
	}
	return &dataBlob{
		cbData: uint32(len(b)),
		pbData: &b[0],
	}
}

func blobToBytes(b *dataBlob) []byte {
	if b == nil || b.cbData == 0 || b.pbData == nil {
		return nil
	}
	out := make([]byte, b.cbData)
	copy(out, unsafe.Slice(b.pbData, b.cbData))
	return out
}

func dpapiAvailable() bool {
	return procCryptProtectData.Find() == nil && procCryptUnprotectData.Find() == nil
}

func dpapiProtect(plain []byte) ([]byte, error) {
	if !dpapiAvailable() {
		return nil, errors.New("windows DPAPI unavailable")
	}
	inBlob := bytesToBlob(plain)
	entBlob := bytesToBlob(dpapiEntropy)
	var outBlob dataBlob
	r1, _, err := procCryptProtectData.Call(
		uintptr(unsafe.Pointer(inBlob)),
		0,
		uintptr(unsafe.Pointer(entBlob)),
		0,
		0,
		uintptr(cryptProtectUIForbidden),
		uintptr(unsafe.Pointer(&outBlob)),
	)
	if r1 == 0 {
		return nil, err
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(outBlob.pbData)))
	return blobToBytes(&outBlob), nil
}

func dpapiUnprotect(cipherText []byte) ([]byte, error) {
	if !dpapiAvailable() {
		return nil, errors.New("windows DPAPI unavailable")
	}
	inBlob := bytesToBlob(cipherText)
	entBlob := bytesToBlob(dpapiEntropy)
	var outBlob dataBlob
	r1, _, err := procCryptUnprotectData.Call(
		uintptr(unsafe.Pointer(inBlob)),
		0,
		uintptr(unsafe.Pointer(entBlob)),
		0,
		0,
		uintptr(cryptProtectUIForbidden),
		uintptr(unsafe.Pointer(&outBlob)),
	)
	if r1 == 0 {
		return nil, err
	}
	defer procLocalFree.Call(uintptr(unsafe.Pointer(outBlob.pbData)))
	return blobToBytes(&outBlob), nil
}
