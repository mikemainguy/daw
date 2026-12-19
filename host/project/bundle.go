package project

// A project bundle is a directory:
//
//	<name>.dawproj/
//	  project.json   the model, pretty-printed for diffs
//	  audio/         every source file a clip references, copied in on import
//
// Clips reference audio by bundle-relative path, so a bundle can be moved,
// copied or committed to git as a unit.

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	BundleExt = ".dawproj"
	FileName  = "project.json"
	AudioDir  = "audio"
)

// MissingAudioError reports sources that are referenced but not in the bundle.
// Open returns the project alongside it, so a caller can offer to relink.
type MissingAudioError struct{ Missing []string }

func (e *MissingAudioError) Error() string {
	return fmt.Sprintf("missing audio in bundle: %s", strings.Join(e.Missing, ", "))
}

// Save validates p and writes it to dir atomically: project.json is replaced in
// one rename, so a crash leaves either the old file or the new one.
func Save(dir string, p *Project) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, AudioDir), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(normalized(p.Clone()), "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, FileName), append(b, '\n'))
}

// Open reads and validates the bundle at dir. If audio is missing it returns the
// project and a *MissingAudioError.
func Open(dir string) (*Project, error) {
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		return nil, err
	}
	var v struct {
		SchemaVersion int `json:"schemaVersion"`
	}
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	if v.SchemaVersion > SchemaVersion {
		return nil, fmt.Errorf("%s was written by a newer version (schema %d, this build reads %d)",
			FileName, v.SchemaVersion, SchemaVersion)
	}
	p := &Project{}
	if err := json.Unmarshal(b, p); err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	normalized(p)
	if err := p.Validate(); err != nil {
		return nil, err
	}
	var missing []string
	for _, s := range p.Sources() {
		if fi, err := os.Stat(SourcePath(dir, s)); err != nil || !fi.Mode().IsRegular() {
			missing = append(missing, s)
		}
	}
	if len(missing) > 0 {
		return p, &MissingAudioError{missing}
	}
	return p, nil
}

// normalized makes empty lists [] rather than null, in memory and in the file.
func normalized(p *Project) *Project {
	if p.Tracks == nil {
		p.Tracks = []Track{}
	}
	for i := range p.Tracks {
		if p.Tracks[i].Clips == nil {
			p.Tracks[i].Clips = []Clip{}
		}
	}
	return p
}

// SourcePath turns a clip source into an absolute file path inside the bundle.
func SourcePath(dir, source string) string {
	return filepath.Join(dir, filepath.FromSlash(source))
}

// Import copies src into the bundle's audio/ directory and returns the source
// path clips should use. Re-importing identical content returns the existing
// file; a different file with the same name gets a numbered name.
func Import(dir, src string) (string, error) {
	sum, err := hashFile(src)
	if err != nil {
		return "", err
	}
	audio := filepath.Join(dir, AudioDir)
	if err := os.MkdirAll(audio, 0o755); err != nil {
		return "", err
	}
	base := filepath.Base(src)
	ext := filepath.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for n := 1; ; n++ {
		name := base
		if n > 1 {
			name = fmt.Sprintf("%s-%d%s", stem, n, ext)
		}
		dst := filepath.Join(audio, name)
		existing, err := hashFile(dst)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if err := copyAtomic(src, dst); err != nil {
				return "", err
			}
			return AudioDir + "/" + name, nil
		case err != nil:
			return "", err
		case existing == sum:
			return AudioDir + "/" + name, nil
		}
	}
}

// CopySource copies one source file from bundle src to bundle dst, keeping its
// relative path. Used by save-as.
func CopySource(srcDir, dstDir, source string) error {
	if err := CheckSource(source); err != nil {
		return err
	}
	dst := SourcePath(dstDir, source)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	return copyAtomic(SourcePath(srcDir, source), dst)
}

func hashFile(p string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(p)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

func copyAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeAtomicFrom(dst, in)
}

func writeAtomic(dst string, b []byte) error {
	return writeAtomicFrom(dst, strings.NewReader(string(b)))
}

// writeAtomicFrom writes to a temp file beside dst, syncs it, and renames it over dst.
func writeAtomicFrom(dst string, r io.Reader) (err error) {
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
		}
	}()
	if _, err = io.Copy(tmp, r); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}
