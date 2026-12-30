// Package macosbuild is the build of pullgate for macOS on Intel
// (DESIGN.md, "macOS", "The Intel build"). Go needs a newer macOS than
// 10.15 and 11 only for one function: crypto/x509 calls
// SecTrustCopyCertificateChain, which macOS has since version 12. The
// overlay replaces that one call by the two older functions that do the
// same. Imports checks that the built program needs nothing else that
// macOS 10.15 does not have.
package macosbuild

import (
	"bytes"
	"crypto/sha256"
	"debug/macho"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// pkg is the folder of the patched package below GOROOT.
const pkg = "src/crypto/x509/internal/macos"

// ErrGoChanged: the Go of this build has a file that nobody has compared
// with the patch yet.
var ErrGoChanged = errors.New("go changed a file that the patch for macOS 10.15 replaces")

// change is one file of Go that the overlay replaces.
type change struct {
	name string
	// known are the SHA-256s of Go's own file that a person has read the
	// patch against. The first is the one of Go 1.26.0 to 1.27.2.
	known    []string
	from, to string
}

var changes = []change{
	{
		name: "security.go", known: []string{"1ba9ecfaa2764ecf63f324c8fc424b06a7191e61da1f94e30f62c78af8c4422a"},
		from: `//go:cgo_import_dynamic x509_SecTrustCopyCertificateChain SecTrustCopyCertificateChain "/System/Library/Frameworks/Security.framework/Versions/A/Security"

func SecTrustCopyCertificateChain(trustObj CFRef) (CFRef, error) {
	ret := syscall(abi.FuncPCABI0(x509_SecTrustCopyCertificateChain_trampoline), uintptr(trustObj), 0, 0, 0, 0, 0)
	if ret == 0 {
		return 0, OSStatus{"SecTrustCopyCertificateChain", int32(ret)}
	}
	return CFRef(ret), nil
}
func x509_SecTrustCopyCertificateChain_trampoline()
`,
		to: `//go:cgo_import_dynamic x509_SecTrustGetCertificateCount SecTrustGetCertificateCount "/System/Library/Frameworks/Security.framework/Versions/A/Security"
//go:cgo_import_dynamic x509_SecTrustGetCertificateAtIndex SecTrustGetCertificateAtIndex "/System/Library/Frameworks/Security.framework/Versions/A/Security"

// SecTrustCopyCertificateChain is a patch of pullgate: macOS 10.15 and 11
// do not have the function of this name. The array does not own the
// certificates: they live as long as trustObj, which the caller keeps
// until it has read them.
func SecTrustCopyCertificateChain(trustObj CFRef) (CFRef, error) {
	n := int(syscall(abi.FuncPCABI0(x509_SecTrustGetCertificateCount_trampoline), uintptr(trustObj), 0, 0, 0, 0, 0))
	if n <= 0 {
		return 0, OSStatus{"SecTrustGetCertificateCount", int32(n)}
	}
	chain := CFArrayCreateMutable()
	for i := 0; i < n; i++ {
		cert := syscall(abi.FuncPCABI0(x509_SecTrustGetCertificateAtIndex_trampoline), uintptr(trustObj), uintptr(i), 0, 0, 0, 0)
		if cert == 0 {
			CFRelease(chain)
			return 0, OSStatus{"SecTrustGetCertificateAtIndex", 0}
		}
		CFArrayAppendValue(chain, CFRef(cert))
	}
	return chain, nil
}
func x509_SecTrustGetCertificateCount_trampoline()
func x509_SecTrustGetCertificateAtIndex_trampoline()
`,
	},
	{
		name: "security.s", known: []string{"1bcdb3e38afa2cbb67357e402019d3302ef100b1da2e444ad5c996a5e3dabbfa"},
		from: `TEXT ·x509_SecTrustCopyCertificateChain_trampoline(SB),NOSPLIT,$0-0
	JMP x509_SecTrustCopyCertificateChain(SB)
`,
		to: `TEXT ·x509_SecTrustGetCertificateCount_trampoline(SB),NOSPLIT,$0-0
	JMP x509_SecTrustGetCertificateCount(SB)
TEXT ·x509_SecTrustGetCertificateAtIndex_trampoline(SB),NOSPLIT,$0-0
	JMP x509_SecTrustGetCertificateAtIndex(SB)
`,
	},
}

// Overlay writes the patched files and overlay.json to dir, for
// "go build -overlay", and returns the path of overlay.json. It stops when
// Go's own file is not one that the patch was made for (ErrGoChanged).
func Overlay(goroot, dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	replace := map[string]string{}
	for _, c := range changes {
		from := filepath.Join(goroot, filepath.FromSlash(pkg), c.name)
		b, err := os.ReadFile(from) //nolint:gosec // a file of the Go installation
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: %w (docs/releasing.md, \"The macOS builds\")", ErrGoChanged, err)
		}
		if err != nil {
			return "", err
		}
		if sum := sha256.Sum256(b); !slices.Contains(c.known, hex.EncodeToString(sum[:])) {
			return "", fmt.Errorf("%w: %s has the SHA-256 %x. Fix: compare it with the one of Go 1.27.2, then add the SHA-256 to internal/macosbuild and change the patch when it needs it, or end the support of macOS 10.15 and 11 (docs/releasing.md, \"The macOS builds\")", ErrGoChanged, from, sum)
		}
		if bytes.Count(b, []byte(c.from)) != 1 {
			return "", fmt.Errorf("%s: the text to replace is not there once. This is a bug in internal/macosbuild", from)
		}
		to := filepath.Join(dir, c.name)
		if err := os.WriteFile(to, bytes.Replace(b, []byte(c.from), []byte(c.to), 1), 0o644); err != nil { //nolint:gosec // build files, not secret
			return "", err
		}
		replace[from] = to
	}
	j, err := json.MarshalIndent(map[string]any{"Replace": replace}, "", "\t")
	if err != nil {
		return "", err
	}
	p := filepath.Join(dir, "overlay.json")
	return p, os.WriteFile(p, append(j, '\n'), 0o644) //nolint:gosec // build files, not secret
}

// known are the symbols that macOS 10.15 has, one a line.
//
//go:embed symbols-10.15.txt
var known string

// Imports checks that the program at path is for Intel, and imports only
// symbols of the list symbols-10.15.txt. A symbol that is not in the list
// can be missing on macOS 10.15, and then the program does not start.
func Imports(path string) error {
	f, err := macho.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if f.Cpu != macho.CpuAmd64 {
		return fmt.Errorf("%s is for %v, not for Intel", path, f.Cpu)
	}
	syms, err := f.ImportedSymbols()
	if err != nil {
		return err
	}
	if len(syms) == 0 {
		return errors.New("the program imports nothing. This is not a program that Go built for macOS")
	}
	list := symbols()
	var bad []string
	for _, s := range syms {
		if !slices.Contains(list, s) {
			bad = append(bad, s)
		}
	}
	if len(bad) > 0 {
		slices.Sort(bad)
		return fmt.Errorf("%s imports symbols that macOS 10.15 may not have: %s. Fix: when Apple's documentation says that 10.15 has them, add them to internal/macosbuild/symbols-10.15.txt; else do not use them", path, strings.Join(slices.Compact(bad), " "))
	}
	return nil
}

func symbols() []string {
	var out []string
	for l := range strings.Lines(known) {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out = append(out, l)
		}
	}
	return out
}
