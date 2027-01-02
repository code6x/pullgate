package recipe

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"github.com/code6x/pullgate/internal/testgit"
)

// The fuzz tests of this package (CONTRIBUTING.md, "Fuzz tests").

// tarBlock is one raw block of a tar stream with its header, and the body
// after it. The checksum is empty: fixSums writes it. It also makes headers
// that the tar writer of Go refuses.
func tarBlock(name string, typ byte, body string) []byte {
	h := make([]byte, 512)
	copy(h[0:100], name)
	copy(h[100:], "0000644\x000000000\x000000000\x00")
	copy(h[124:], fmt.Sprintf("%011o\x0000000000000\x00", len(body)))
	h[156] = typ
	copy(h[257:], "ustar\x0000")
	h = append(h, body...)
	return append(h, make([]byte, (512-len(body)%512)%512)...)
}

// sparse is a file with holes only: it has the size, but the archive holds
// no data of it.
func sparse(name string, size int) []byte {
	var rec string
	for _, kv := range [][2]string{{"GNU.sparse.major", "0"}, {"GNU.sparse.minor", "1"}, {"GNU.sparse.name", name}, {"GNU.sparse.size", strconv.Itoa(size)}, {"GNU.sparse.numblocks", "1"}, {"GNU.sparse.map", strconv.Itoa(size) + ",0"}} {
		// Each record starts with its own length.
		s := " " + kv[0] + "=" + kv[1] + "\n"
		n := len(s) + 2
		rec += strconv.Itoa(n) + s
	}
	return append(tarBlock("x", tar.TypeXHeader, rec), tarBlock(name, tar.TypeReg, "")...)
}

// fixSums writes the right checksum into each header of a tar stream. With
// it a changed byte of a header gets to the checks of pullgate: the tar
// reader refuses a wrong checksum first.
func fixSums(b []byte) []byte {
	b = bytes.Clone(b)
	for i := 0; i+512 <= len(b); {
		h := b[i : i+512]
		i += 512
		if bytes.Count(h, []byte{0}) == 512 {
			continue
		}
		copy(h[148:156], "        ")
		sum := 0
		for _, c := range h {
			sum += int(c)
		}
		copy(h[148:156], fmt.Sprintf("%06o\x00 ", sum))
		size, err := strconv.ParseInt(strings.Trim(string(h[124:136]), " \x00"), 8, 64)
		if err == nil && size > 0 && size < int64(len(b)) {
			i += int(size+511) / 512 * 512
		}
	}
	return b
}

func gz(t testing.TB, b []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	zw, err := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zw.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// rawTar is the tar stream in a .tar.gz, without the empty blocks at its end.
func rawTar(t testing.TB, packed []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	for len(b) >= 512 && bytes.Count(b[len(b)-512:], []byte{0}) == 512 {
		b = b[:len(b)-512]
	}
	return b
}

// checkUnpack unpacks the archive as "recipe fetch" does after the
// signature, checks the rules of DESIGN.md section 19, and says whether the
// recipe was taken.
func checkUnpack(t testing.TB, packed []byte) bool {
	t.Helper()
	// Some levels above the folder of the recipes: what a ".." writes is
	// seen there.
	top := testgit.PrivateDir(t)
	dir := filepath.Join(top, "a", "b", "c", "recipes")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &Fetcher{Dir: dir, UID: uint32(os.Geteuid()), Look: func(string) (string, error) { return "/bin/x", nil }}
	src := Source{URL: "https://github.com/example-org/example-recipe/releases/download/v1.2.3/" + file, Owner: "example-org", Repo: "example-recipe", Version: "1.2.3", File: file}
	s := sha256.Sum256(packed)
	sum := hex.EncodeToString(s[:])
	final, m, err := f.unpack(src, packed, sum)

	files := map[string]string{} // the SHA-256 of each file of the recipe
	total, folders := int64(0), 0
	werr := filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if strings.HasPrefix(dir+"/", p+"/") || p == filepath.Dir(filepath.Dir(final)) || p == filepath.Dir(final) {
			return nil // a folder above the recipe
		}
		rel, rerr := filepath.Rel(final, p)
		if final == "" || rerr != nil || !filepath.IsLocal(rel) {
			t.Errorf("there is %q outside of the recipe", p)
			return nil
		}
		if fi.IsDir() {
			folders++
			if fi.Mode() != fs.ModeDir|0o755 {
				t.Errorf("the folder %q has the mode %v", rel, fi.Mode())
			}
			return nil
		}
		if fi.Mode() != 0o644 && fi.Mode() != 0o755 {
			t.Errorf("%q has the mode %v", rel, fi.Mode())
			return nil
		}
		if rel == RecordName {
			return nil
		}
		total += fi.Size()
		if fi.Size() > 16<<20 {
			t.Errorf("the file %q has %d bytes", rel, fi.Size())
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		fs := sha256.Sum256(b)
		files[rel] = hex.EncodeToString(fs[:])
		return nil
	})
	if werr != nil {
		t.Fatal(werr)
	}
	if err != nil {
		if final != "" || m != nil {
			t.Errorf("an error, but also the folder %q", final)
		}
		return false
	}
	if final != filepath.Join(dir, "example-org", "example-recipe", "1.2.3") {
		t.Errorf("the recipe is in %q", final)
	}
	// 1000 folders above the entries, and the entries can be folders.
	if total > 64<<20 || len(files) > 1000 || folders > 2000 {
		t.Errorf("the recipe has %d files with %d bytes, and %d folders", len(files), total, folders)
	}
	var rec record
	if b, err := os.ReadFile(filepath.Join(final, RecordName)); err != nil || json.Unmarshal(b, &rec) != nil {
		t.Fatalf("the record cannot be read: %v", err)
	}
	if rec.SHA256 != sum || !reflect.DeepEqual(rec.Files, files) {
		t.Errorf("the record is not about the files that are there: %v, %v", rec.Files, files)
	}
	for _, in := range m.Instances {
		if files[in.Config] == "" || (len(in.Setup) > 0 && files[in.Setup[0]] == "") {
			t.Errorf("the instance %+v names a file that is not in the recipe", in)
		}
	}
	// The next fetch finds the folder, and its checks take it.
	if again, m2, err := f.unpack(src, packed, sum); err != nil || again != final || !reflect.DeepEqual(m, m2) {
		t.Errorf("the recipe is refused the second time: %v", err)
	}
	return true
}

// FuzzUnpack: a recipe archive writes only plain files into its own folder,
// within the limits, and nothing at all when it is refused. data is the tar
// stream, or with packed the .tar.gz itself. extra adds that many empty
// files.
func FuzzUnpack(f *testing.F) {
	ok := tarball(f, good())
	raw := rawTar(f, ok)
	if !checkUnpack(f, ok) || !checkUnpack(f, gz(f, fixSums(raw))) {
		f.Fatal("a good recipe is refused")
	}
	if !checkUnpack(f, gz(f, fixSums(append(bytes.Clone(raw), sparse("holes", 4096)...)))) {
		f.Fatal("a good recipe with a file of holes is refused") // so the seed with a large one tests the limit
	}
	f.Add(raw, false, uint16(0))
	f.Add(raw, false, uint16(MaxFiles-len(good())))
	f.Add(raw, false, uint16(MaxFiles-len(good())+1))
	f.Add(ok, true, uint16(0))
	f.Add(ok[:len(ok)/2], true, uint16(0))
	f.Add([]byte("not an archive"), true, uint16(0))
	f.Add([]byte{}, false, uint16(0))
	for _, e := range []entry{
		{name: "../outside", body: "x"}, {name: "a/../../outside", body: "x"}, {name: "/outside", body: "x"}, {name: "..", typ: tar.TypeDir}, {name: "a/../b", body: "x"},
		{name: "./dir/", typ: tar.TypeDir}, {name: "./file", body: "x"}, {name: "./", typ: tar.TypeDir}, {name: ".", body: "x"},
		{name: "link", typ: tar.TypeSymlink, link: "../../outside"}, {name: "link", typ: tar.TypeLink, link: ManifestName},
		{name: "pipe", typ: tar.TypeFifo}, {name: "device", typ: tar.TypeChar}, {name: "device", typ: tar.TypeBlock},
		{name: "setuid", body: "x", mode: 0o4755}, {name: "setgid", body: "x", mode: 0o2755}, {name: "sticky", typ: tar.TypeDir, mode: 0o1777}, {name: "open", body: "x", mode: 0o666},
		{name: ManifestName, body: manifest}, {name: "bin/apply.sh/x", body: "x"}, {name: RecordName, body: "{}"}, {name: "a b", body: "x"}, {name: "a\nb", body: "x"}, {name: `a\b`, body: "x"},
		{name: strings.Repeat("long/", 60) + "x", body: "x"}, {name: strings.Repeat("x", 300), body: "x"}, {typ: tar.TypeXGlobalHeader},
	} {
		// Before and after the good files: an earlier link could change where
		// a later file goes.
		f.Add(rawTar(f, tarball(f, append(good(), e))), false, uint16(0))
		f.Add(rawTar(f, tarball(f, append([]entry{e}, good()...))), false, uint16(0))
	}
	f.Add(rawTar(f, tarball(f, good()[1:])), false, uint16(0)) // no manifest
	deep := strings.Repeat("d/", 900) + "x"
	f.Add(rawTar(f, tarball(f, append(good(), entry{name: "1/" + deep}, entry{name: "2/" + deep}, entry{name: "3/" + deep}))), false, uint16(0))
	f.Add(append(rawTar(f, tarball(f, []entry{{name: "dir", typ: tar.TypeSymlink, link: "../.."}, {name: "dir/outside", body: "x"}})), raw...), false, uint16(0))
	f.Add(append(bytes.Clone(raw), sparse("big", MaxFile+1)...), false, uint16(0))
	f.Add(append(bytes.Clone(raw), tarBlock("x", 'x', "18 path=../outside\n")...), false, uint16(0))
	f.Add(append(bytes.Clone(raw), tarBlock("no-type", 0, "x")...), false, uint16(0))
	f.Add(append(bytes.Clone(raw), tarBlock("old-dir/", '0', "")...), false, uint16(0))
	f.Fuzz(func(t *testing.T, data []byte, packed bool, extra uint16) {
		if len(data) > 1<<20 {
			return
		}
		if !packed {
			data = bytes.Clone(data)
			if extra <= MaxFiles+100 {
				for i := range int(extra) {
					data = append(data, tarBlock("extra/"+strconv.Itoa(i), tar.TypeReg, "")...)
				}
			}
			data = gz(t, fixSums(data))
		}
		checkUnpack(t, data)
	})
}

// TestUnpackTotalLimit: small files that are too large together are refused,
// and nothing stays. It writes 60 MiB, so it is no start input of FuzzUnpack.
func TestUnpackTotalLimit(t *testing.T) {
	raw := rawTar(t, tarball(t, good()))
	for i := range 5 {
		raw = append(raw, sparse("big"+strconv.Itoa(i), 15<<20)...)
	}
	if checkUnpack(t, gz(t, fixSums(raw))) {
		t.Fatal("a recipe of 75 MiB was taken")
	}
}

// FuzzManifest: a manifest that is taken names only files below the recipe
// and programs without a folder, each instance once, and is taken again with
// the same meaning when it is written again.
func FuzzManifest(f *testing.F) {
	full := manifest + "setup = [\"bin/setup.sh\", \"--to\", \"../x y\"]\n\n[[instance]]\nname = \"other\"\nconfig = \"conf/other.toml.in\"\n"
	for _, s := range []string{manifest, full} {
		if _, err := ParseManifest([]byte(s)); err != nil {
			f.Fatalf("a good manifest is refused: %v", err)
		}
		f.Add([]byte(s))
	}
	for _, r := range [][2]string{
		{`"example.toml.in"`, `"../example.toml.in"`}, {`"example.toml.in"`, `"/etc/passwd"`}, {`"example.toml.in"`, `""`}, {`"example.toml.in"`, `"a/../b"`}, {`"example.toml.in"`, `"a\nb"`},
		{`"bin/setup.sh"`, `"../setup.sh"`}, {`"bin/setup.sh"`, `"/bin/sh"`}, {`"bin/setup.sh"`, `"-x"`},
		{`"sh"`, `"/bin/sh"`}, {`"sh"`, `"../sh"`}, {`"sh"`, `"-x"`}, {`"sh"`, `""`},
		{`"other"`, `"example"`}, {`"other"`, `"_add"`}, {`"other"`, `"../x"`}, {`"1.2.3"`, `"1.2.3-rc1"`}, {`"1.2.3"`, `"01.2.3"`}, {`"1.2.3"`, `"1.2.3\n"`},
		{"format = 1", "format = 2"}, {"format = 1", "format = 1\nunknown = 1"}, {"format = 1", "Format = 1"}, {"[[instance]]", "[instance]"},
	} {
		f.Add([]byte(strings.ReplaceAll(full, r[0], r[1])))
	}
	f.Add([]byte("format = 1\nversion = \"1.2.3\"\n"))
	f.Add([]byte{0xff, 0})
	version := regexp.MustCompile(`\A\d+\.\d+\.\d+\z`)
	name := regexp.MustCompile(`\A[a-z0-9][a-z0-9._-]*\z`)
	f.Fuzz(func(t *testing.T, b []byte) {
		m, err := ParseManifest(b)
		if err != nil {
			return
		}
		if m.Format != 1 || !version.MatchString(m.Version) || len(m.Instances) == 0 {
			t.Errorf("a wrong manifest was taken: %+v", m)
		}
		seen := map[string]bool{}
		for _, in := range m.Instances {
			if !name.MatchString(in.Name) || seen[in.Name] {
				t.Errorf("a wrong instance name, or one twice: %q", in.Name)
			}
			seen[in.Name] = true
			paths := []string{in.Config}
			if len(in.Setup) > 0 {
				paths = append(paths, in.Setup[0])
			}
			for _, p := range paths {
				if !filepath.IsLocal(p) || filepath.Clean(p) != p || p == "." || strings.HasPrefix(p, "-") || strings.ContainsAny(p, " \n\x00") {
					t.Errorf("%q is not a file below the recipe", p)
				}
			}
			for _, r := range in.Requires {
				if r == "" || filepath.Base(r) != r || strings.HasPrefix(r, "-") || strings.HasPrefix(r, ".") {
					t.Errorf("%q is not the name of a program", r)
				}
			}
		}
		var out bytes.Buffer
		if err := toml.NewEncoder(&out).Encode(m); err != nil {
			t.Fatal(err)
		}
		again, err := ParseManifest(out.Bytes())
		if err != nil {
			t.Fatalf("a manifest that was taken is refused when it is written again: %v", err)
		}
		x, _ := json.Marshal(m)
		if y, _ := json.Marshal(again); !bytes.Equal(x, y) {
			t.Errorf("the manifest written again means something else: %s, %s", x, y)
		}
	})
}
