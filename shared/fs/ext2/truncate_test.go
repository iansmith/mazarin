package ext2

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"mazzy/shared/blockdev"
)

const tBlock = 4096

// newMemFS returns an empty file system of the given number of 4 KB blocks.
func newMemFS(t *testing.T, blocks int) (*FileSystem, *blockdev.MemBlockDevice) {
	t.Helper()
	dev := blockdev.NewMemBlockDevice("test", 512, uint64(blocks)*8)
	if err := Format(dev, "testfs"); err != nil {
		t.Fatalf("Format: %v", err)
	}
	fs, err := MountRW(dev)
	if err != nil {
		t.Fatalf("MountRW: %v", err)
	}
	return fs, dev
}

func createFile(t *testing.T, fs *FileSystem, path string, data []byte) uint32 {
	t.Helper()
	f, err := fs.Create(path, PermAll644)
	if err != nil {
		t.Fatalf("Create %s: %v", path, err)
	}
	if n, err := f.Write(data); err != nil || n != len(data) {
		t.Fatalf("Write %s = %d, %v", path, n, err)
	}
	return f.InodeNum()
}

func readInum(t *testing.T, fs *FileSystem, inum uint32) []byte {
	t.Helper()
	f, err := fs.OpenInum(inum)
	if err != nil {
		t.Fatalf("OpenInum: %v", err)
	}
	data, err := f.ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	return data
}

// fsck runs e2fsck on a copy of the device. It finds blocks that are marked
// used and belong to nobody, and wrong block counts in inodes.
func fsck(t *testing.T, fs *FileSystem, dev *blockdev.MemBlockDevice) {
	t.Helper()
	tool, err := exec.LookPath("e2fsck")
	if err != nil {
		t.Log("no e2fsck; consistency not checked")
		return
	}
	if err := fs.Sync(); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	var img bytes.Buffer
	buf := make([]byte, dev.BlockSize())
	for lba := uint64(0); lba < dev.NumBlocks(); lba++ {
		if err := dev.ReadBlock(lba, buf); err != nil {
			t.Fatalf("ReadBlock: %v", err)
		}
		img.Write(buf)
	}
	p := filepath.Join(t.TempDir(), "img")
	if err := os.WriteFile(p, img.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(tool, "-fn", p).CombinedOutput(); err != nil {
		t.Errorf("e2fsck: %v\n%s", err, out)
	}
}

// What a truncation cuts off is gone: its blocks are free again, and it does
// not come back when the file grows. The sizes reach the direct, the indirect
// and the double indirect blocks.
func TestTruncateFreesAndZeroes(t *testing.T) {
	const direct, indirect = NDirect * tBlock, (NDirect + tBlock/4) * tBlock
	for _, tc := range []struct{ size, to int }{
		{10000, 0}, {10000, 3}, {10000, 4096}, {10000, 9999},
		{direct + 5*tBlock, 100}, {direct + 5*tBlock, direct}, {direct + 5*tBlock, direct + tBlock + 1},
		{indirect + 5*tBlock, 0}, {indirect + 5*tBlock, direct + 7}, {indirect + 5*tBlock, indirect},
		{indirect + 5*tBlock, indirect + 2*tBlock + 9},
	} {
		fs, dev := newMemFS(t, 4096)
		createFile(t, fs, "/empty", nil) // the root directory has its blocks now
		free := fs.sb.FreeBlocksCount
		inum := createFile(t, fs, "/f", bytes.Repeat([]byte("x"), tc.size))

		if err := fs.Truncate(inum, uint32(tc.to)); err != nil {
			t.Fatalf("%d to %d: Truncate: %v", tc.size, tc.to, err)
		}
		if got := readInum(t, fs, inum); !bytes.Equal(got, bytes.Repeat([]byte("x"), tc.to)) {
			t.Errorf("%d to %d: %d bytes left, or not the first ones", tc.size, tc.to, len(got))
		}
		// A file written with the short size from the start uses as much.
		used := free - fs.sb.FreeBlocksCount
		createFile(t, fs, "/short", bytes.Repeat([]byte("x"), tc.to))
		if want := free - used - fs.sb.FreeBlocksCount; used != want {
			t.Errorf("%d to %d: file uses %d blocks, want %d", tc.size, tc.to, used, want)
		}
		if err := fs.Truncate(inum, uint32(tc.size)); err != nil {
			t.Fatalf("%d to %d: growing: %v", tc.size, tc.to, err)
		}
		want := append(bytes.Repeat([]byte("x"), tc.to), make([]byte, tc.size-tc.to)...)
		if got := readInum(t, fs, inum); !bytes.Equal(got, want) {
			t.Errorf("%d to %d: old bytes came back when the file grew", tc.size, tc.to)
		}
		fsck(t, fs, dev)
		for _, p := range []string{"/f", "/short"} {
			if err := fs.Remove(p); err != nil {
				t.Fatalf("Remove: %v", err)
			}
		}
		if fs.sb.FreeBlocksCount != free {
			t.Errorf("%d to %d: %d blocks free after the files are gone, want %d", tc.size, tc.to, fs.sb.FreeBlocksCount, free)
		}
	}
}

func TestTruncateOfADirectoryIsRefused(t *testing.T) {
	fs, _ := newMemFS(t, 256)
	if err := fs.Truncate(InodeRoot, 0); !errors.Is(err, ErrNotFile) {
		t.Errorf("Truncate of the root directory = %v, want %v", err, ErrNotFile)
	}
}

// A write that fills the file system reports how much it wrote, that part is in
// the file, and nothing is lost for good.
func TestWriteOnAFullFileSystem(t *testing.T) {
	fs, dev := newMemFS(t, 256)
	createFile(t, fs, "/first", nil) // the root directory has its blocks now
	free := fs.sb.FreeBlocksCount
	f, err := fs.Create("/full", PermAll644)
	if err != nil {
		t.Fatal(err)
	}
	data := make([]byte, (int(free)+10)*tBlock)
	for i := range data {
		data[i] = byte(i/tBlock) | 1
	}
	n, err := f.Write(data)
	if !errors.Is(err, ErrNoSpace) || n == 0 {
		t.Fatalf("Write = %d, %v, want a part and %v", n, err, ErrNoSpace)
	}
	if got := readInum(t, fs, f.InodeNum()); !bytes.Equal(got, data[:n]) {
		t.Errorf("file holds %d bytes, want the %d that Write reported", len(got), n)
	}
	if fs.sb.FreeBlocksCount != 0 {
		t.Errorf("%d blocks free", fs.sb.FreeBlocksCount)
	}
	fsck(t, fs, dev)
	if err := fs.Remove("/full"); err != nil {
		t.Fatal(err)
	}
	if fs.sb.FreeBlocksCount != free {
		t.Errorf("%d blocks free after Remove, want %d", fs.sb.FreeBlocksCount, free)
	}
}

// The block after the last direct one needs a pointer block too. When only one
// block is left the write fails, and that block must stay free.
func TestWriteWithNoRoomForThePointerBlock(t *testing.T) {
	fs, _ := newMemFS(t, 256)
	inum := createFile(t, fs, "/f", make([]byte, NDirect*tBlock))
	createFile(t, fs, "/fill", make([]byte, 1))
	for fs.sb.FreeBlocksCount > 1 {
		if _, err := fs.allocBlock(); err != nil {
			t.Fatal(err)
		}
	}
	f, err := fs.OpenInum(inum)
	if err != nil {
		t.Fatal(err)
	}
	f.Seek(NDirect * tBlock)
	if n, err := f.Write([]byte("x")); n != 0 || !errors.Is(err, ErrNoSpace) {
		t.Errorf("Write = %d, %v, want 0, %v", n, err, ErrNoSpace)
	}
	if fs.sb.FreeBlocksCount != 1 {
		t.Errorf("%d blocks free, want 1", fs.sb.FreeBlocksCount)
	}
}

func TestRenameOntoItself(t *testing.T) {
	fs, dev := newMemFS(t, 256)
	inum := createFile(t, fs, "/f", []byte("data"))
	if err := fs.Rename("/f", "/f"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if got, err := fs.ResolveInode("/f"); err != nil || got != inum {
		t.Fatalf("/f is inode %d, %v, want %d", got, err, inum)
	}
	if got := readInum(t, fs, inum); string(got) != "data" {
		t.Errorf("content = %q", got)
	}
	fsck(t, fs, dev)
}

var errDevice = errors.New("device error")

// failingDev refuses writes after the next `left` ones, unless left is negative.
type failingDev struct {
	*blockdev.MemBlockDevice
	left int
}

func (d *failingDev) WriteBlock(lba uint64, buf []byte) error {
	if d.left == 0 {
		return errDevice
	}
	d.left--
	return d.MemBlockDevice.WriteBlock(lba, buf)
}

func newFailingFS(t *testing.T) (*FileSystem, *failingDev) {
	t.Helper()
	dev := &failingDev{blockdev.NewMemBlockDevice("test", 512, 256*8), -1}
	if err := Format(dev, "testfs"); err != nil {
		t.Fatalf("Format: %v", err)
	}
	fs, err := MountRW(dev)
	if err != nil {
		t.Fatalf("MountRW: %v", err)
	}
	return fs, dev
}

// A truncation that fails must not give away blocks the file still has.
func TestTruncateOnAFailingDevice(t *testing.T) {
	const size = (NDirect + 5) * tBlock
	for _, to := range []uint32{0, 2 * tBlock, (NDirect + 2) * tBlock} {
		failed := 0
		for left := 0; ; left++ {
			fs, dev := newFailingFS(t)
			createFile(t, fs, "/first", nil) // takes the first inode
			f := createFile(t, fs, "/f", bytes.Repeat([]byte("f"), size))
			dev.left = left
			err := fs.Truncate(f, to)
			dev.left = -1
			if err == nil {
				break
			}
			failed++
			g := createFile(t, fs, "/g", bytes.Repeat([]byte("g"), size))
			if bytes.ContainsRune(readInum(t, fs, f), 'g') {
				t.Fatalf("to %d, %d writes: /f shows the data of /g", to, left)
			}
			if err := fs.Truncate(f, 0); err != nil {
				t.Fatalf("to %d, %d writes: second truncation: %v", to, left, err)
			}
			createFile(t, fs, "/h", bytes.Repeat([]byte("h"), size))
			if bytes.ContainsRune(readInum(t, fs, g), 'h') {
				t.Fatalf("to %d, %d writes: /g shows the data of /h", to, left)
			}
		}
		if failed == 0 {
			t.Fatalf("to %d: no write failed", to)
		}
	}
}

// Without its inode, what was written is not in the file.
func TestWriteThatCannotStoreTheInode(t *testing.T) {
	for left := 0; ; left++ {
		fs, dev := newFailingFS(t)
		inum := createFile(t, fs, "/f", nil)
		f, err := fs.OpenInum(inum)
		if err != nil {
			t.Fatal(err)
		}
		dev.left = left
		n, err := f.Write([]byte("hello"))
		dev.left = -1
		if err == nil {
			break
		}
		if got := len(readInum(t, fs, inum)); got < n {
			t.Fatalf("%d writes: Write = %d, %v, but the file holds %d bytes", left, n, err, got)
		}
	}
}
