package console

import (
	"image/png"
	"os"
	"path/filepath"
)

// WriteFile saves the screenshot as a PNG that only the current user can read,
// since a console can show secrets. It replaces an existing file in one step.
func (s *Screenshot) WriteFile(path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".console-*.png") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // no effect once renamed
	err = png.Encode(f, s.Image)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
