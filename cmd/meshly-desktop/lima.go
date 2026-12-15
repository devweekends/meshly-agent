package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Lima runs Meshly's Linux VM on Macs. When a Mac has no Lima the app can use,
// the app fetches this release of Lima itself, so an owner needs neither
// Homebrew nor a Terminal command for it. The file is checked against the
// SHA-256 in Lima's SHA256SUMS for that release; a new version means a new
// version, URL and checksum here, in one change.
const (
	limaVersion = "2.3.1"
	limaURL     = "https://github.com/lima-vm/lima/releases/download/v" + limaVersion + "/lima-" + limaVersion + "-Darwin-arm64.tar.gz"
	limaSHA256  = "79d2b6c357cfd1c4a93ead440d7f545c5b5e159d1c2090c4a2b418cfa4198bc1"
	limaSizeMB  = 50        // what the owner is told before it downloads
	limaMaxSize = 200 << 20 // the most it reads: more is not Lima's release
)

// limaDir is where the app keeps its own Lima, laid out as in Lima's release:
// bin/limactl, and share/lima beside it, where limactl finds the guest agent
// it copies into the VM.
func limaDir() string { return filepath.Join(dataDir(), "lima", limaVersion) }

// ownLimactl is the app's own limactl, or "" before the app has fetched it.
func ownLimactl() string {
	p := filepath.Join(limaDir(), "bin", "limactl")
	if info, err := os.Stat(p); err == nil && !info.IsDir() {
		return p
	}
	return ""
}

// limaKeep says which files of Lima's release the app keeps: limactl, what it
// reads from share/lima (guest agents, templates) and Lima's license. Lima's
// other commands, drivers, menus and manuals stay out (about 60 MB).
func limaKeep(name string) bool {
	return name == "bin/limactl" || strings.HasPrefix(name, "share/lima/") || name == "share/doc/lima/LICENSE"
}

// fetchLima downloads Lima's release from url, checks it against sum and
// unpacks what limaKeep keeps into dir, replacing what was there only once
// all of it is in place. progress gets the bytes read so far and the total
// (-1 when the server doesn't say).
func fetchLima(ctx context.Context, url, sum, dir string, progress func(done, total int64)) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	// Beside dir, so the last step is a rename on the same disk.
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".lima-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	archive := filepath.Join(tmp, "lima.tar.gz")
	if err := downloadChecked(ctx, url, archive, sum, progress); err != nil {
		return err
	}
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	unpacked := filepath.Join(tmp, "lima")
	if err := unpackLima(f, unpacked); err != nil {
		return fmt.Errorf("Lima's release: %w", err)
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	return os.Rename(unpacked, dir)
}

// downloadChecked saves url to file, if its SHA-256 is sum.
func downloadChecked(ctx context.Context, url, file, sum string, progress func(done, total int64)) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	// Long enough for 50 MB on a slow line; a stalled one fails in the end.
	resp, err := (&http.Client{Timeout: 30 * time.Minute}).Do(req)
	if err != nil {
		return fmt.Errorf("could not download Lima: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("could not download Lima: %s answered %s", req.URL.Host, resp.Status)
	}
	out, err := os.Create(file)
	if err != nil {
		return err
	}
	defer out.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), &progressReader{r: io.LimitReader(resp.Body, limaMaxSize+1), total: resp.ContentLength, report: progress})
	if err != nil {
		return fmt.Errorf("could not download Lima: %w", err)
	}
	if n > limaMaxSize {
		return errors.New("could not download Lima: the file is far larger than Lima's release")
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != sum {
		return fmt.Errorf("the downloaded Lima is not Lima's release %s (its SHA-256 is %s, not %s): nothing was installed", limaVersion, got, sum)
	}
	return out.Close()
}

// progressReader tells report how far a download has come.
type progressReader struct {
	r      io.Reader
	done   int64
	total  int64
	report func(done, total int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.done += int64(n)
	if p.report != nil && n > 0 {
		p.report(p.done, p.total)
	}
	return n, err
}

// unpackLima writes the files limaKeep keeps from Lima's release (a gzipped
// tar) into dest. Names that would leave dest, links and devices are not
// written. It fails if limactl is not among them.
func unpackLima(r io.Reader, dest string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if name == "." || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") || !limaKeep(name) {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if h.Mode&0o111 != 0 {
				mode = 0o755
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, io.LimitReader(tr, limaMaxSize))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			if name == "bin/limactl" {
				found = true
			}
		}
	}
	if !found {
		return errors.New("it has no bin/limactl")
	}
	return nil
}
