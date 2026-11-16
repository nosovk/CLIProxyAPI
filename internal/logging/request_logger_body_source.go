package logging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	log "github.com/sirupsen/logrus"
)

// FileBodySource stores large log sections as ordered temp-file parts.
type FileBodySource struct {
	mu           sync.Mutex
	dir          string
	paths        []string
	cleaned      bool
	maxBytes     int
	bytesWritten int
	truncated    bool
	format       string
}

// Format returns the request-log format captured when the source was created.
func (s *FileBodySource) Format() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.format
}

func newLimitedFileBodySourceInDir(baseDir, prefix string, maxBytes int) (*FileBodySource, error) {
	source, err := NewFileBodySourceInDir(baseDir, prefix)
	if err != nil {
		return nil, err
	}
	source.maxBytes = maxBytes
	return source, nil
}

// NewFileBodySourceInDir creates a temp-backed source under baseDir.
func NewFileBodySourceInDir(baseDir string, prefix string) (*FileBodySource, error) {
	prefix = sanitizeTempPrefix(prefix)
	baseDir = strings.TrimSpace(baseDir)
	if baseDir == "" {
		return nil, fmt.Errorf("base directory is required")
	}
	if errMkdir := os.MkdirAll(baseDir, 0755); errMkdir != nil {
		return nil, errMkdir
	}
	dir, errCreate := os.MkdirTemp(baseDir, "request-log-parts-"+prefix+"-*")
	if errCreate != nil {
		return nil, errCreate
	}
	return &FileBodySource{dir: dir}, nil
}

func sanitizeTempPrefix(prefix string) string {
	prefix = strings.TrimSpace(prefix)
	if prefix == "" {
		return "log"
	}
	var builder strings.Builder
	for _, r := range prefix {
		switch {
		case r >= 'a' && r <= 'z':
			builder.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			builder.WriteRune(r)
		case r >= '0' && r <= '9':
			builder.WriteRune(r)
		case r == '-' || r == '_':
			builder.WriteRune(r)
		default:
			builder.WriteByte('-')
		}
	}
	out := strings.Trim(builder.String(), "-_")
	if out == "" {
		return "log"
	}
	return out
}

// CreatePart creates one ordered detail log part.
func (s *FileBodySource) CreatePart(prefix string) (*os.File, error) {
	if s == nil {
		return nil, fmt.Errorf("file body source is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleaned {
		return nil, fmt.Errorf("file body source has been cleaned")
	}
	prefix = sanitizeTempPrefix(prefix)
	if errMkdir := os.MkdirAll(s.dir, 0755); errMkdir != nil {
		return nil, errMkdir
	}
	file, errCreate := os.CreateTemp(s.dir, prefix+"-*.tmp")
	if errCreate != nil {
		return nil, errCreate
	}
	s.paths = append(s.paths, file.Name())
	return file, nil
}

// AppendPart appends one complete ordered part to the source.
func (s *FileBodySource) AppendPart(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil
	}
	if !bytes.HasSuffix(data, []byte("\n")) {
		data = append(bytes.Clone(data), '\n')
	}
	return s.appendPartBytes(data)
}

func (s *FileBodySource) appendPartBytes(data []byte) error {
	if s == nil {
		return fmt.Errorf("file body source is nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleaned {
		return fmt.Errorf("file body source has been cleaned")
	}
	if s.maxBytes > 0 {
		remaining := s.maxBytes - s.bytesWritten
		if remaining <= 0 {
			s.truncated = true
			return nil
		}
		if len(data) > remaining {
			data = data[:remaining]
			s.truncated = true
		}
	}
	if errMkdir := os.MkdirAll(s.dir, 0755); errMkdir != nil {
		return errMkdir
	}
	file, errCreate := os.CreateTemp(s.dir, "part-*.tmp")
	if errCreate != nil {
		return errCreate
	}
	s.paths = append(s.paths, file.Name())
	written, writeErr := file.Write(data)
	s.bytesWritten += written
	if errClose := file.Close(); errClose != nil {
		if writeErr == nil {
			writeErr = errClose
		}
	}
	return writeErr
}

// AppendBytes appends raw bytes to a single ordered part.
func (s *FileBodySource) AppendBytes(data []byte) error {
	if s == nil {
		return fmt.Errorf("file body source is nil")
	}
	if len(data) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleaned {
		return fmt.Errorf("file body source has been cleaned")
	}
	if s.maxBytes > 0 {
		remaining := s.maxBytes - s.bytesWritten
		if remaining <= 0 {
			s.truncated = true
			return nil
		}
		if len(data) > remaining {
			data = data[:remaining]
			s.truncated = true
		}
	}
	if errMkdir := os.MkdirAll(s.dir, 0755); errMkdir != nil {
		return errMkdir
	}

	var file *os.File
	var errOpen error
	if len(s.paths) == 0 {
		file, errOpen = os.CreateTemp(s.dir, "part-*.tmp")
		if errOpen == nil {
			s.paths = append(s.paths, file.Name())
		}
	} else {
		file, errOpen = os.OpenFile(s.paths[len(s.paths)-1], os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	}
	if errOpen != nil {
		return errOpen
	}

	written, writeErr := file.Write(data)
	s.bytesWritten += written
	if errClose := file.Close(); errClose != nil {
		if writeErr == nil {
			writeErr = errClose
		}
	}
	return writeErr
}

// AppendWriterTo streams w into the current ordered part without buffering the full payload.
func (s *FileBodySource) AppendWriterTo(w io.WriterTo) (int64, error) {
	if s == nil {
		return 0, fmt.Errorf("file body source is nil")
	}
	if w == nil {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleaned {
		return 0, fmt.Errorf("file body source has been cleaned")
	}
	remaining := 0
	if s.maxBytes > 0 {
		remaining = s.maxBytes - s.bytesWritten
		if remaining <= 0 {
			s.truncated = true
			return 0, nil
		}
	}
	if errMkdir := os.MkdirAll(s.dir, 0755); errMkdir != nil {
		return 0, errMkdir
	}

	var file *os.File
	var errOpen error
	if len(s.paths) == 0 {
		file, errOpen = os.CreateTemp(s.dir, "part-*.tmp")
		if errOpen == nil {
			s.paths = append(s.paths, file.Name())
		}
	} else {
		file, errOpen = os.OpenFile(s.paths[len(s.paths)-1], os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	}
	if errOpen != nil {
		return 0, errOpen
	}

	out := &limitedPartWriter{file: file, limited: s.maxBytes > 0, remaining: remaining}
	_, writeErr := w.WriteTo(out)
	s.bytesWritten += out.written
	if out.truncated {
		// The limit stops the producer early; that is not a write failure.
		s.truncated = true
		writeErr = out.err
	}
	if errClose := file.Close(); errClose != nil {
		if writeErr == nil {
			writeErr = errClose
		}
	}
	return int64(out.written), writeErr
}

// errPartLimitReached stops a streaming producer once the source is full.
var errPartLimitReached = errors.New("file body source limit reached")

// limitedPartWriter applies a source's write limit to a streamed part.
type limitedPartWriter struct {
	file      io.Writer
	limited   bool
	remaining int
	written   int
	truncated bool
	err       error
}

func (w *limitedPartWriter) Write(data []byte) (int, error) {
	overflow := w.limited && len(data) > w.remaining
	if overflow {
		data = data[:w.remaining]
	}
	n, errWrite := w.file.Write(data)
	w.written += n
	w.remaining -= n
	if overflow {
		w.truncated, w.err = true, errWrite
		if errWrite == nil {
			errWrite = errPartLimitReached
		}
	}
	return n, errWrite
}

// Truncated reports whether the source dropped bytes because of its write limit.
func (s *FileBodySource) Truncated() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.truncated
}

// HasPayload reports whether any detail parts were recorded.
func (s *FileBodySource) HasPayload() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.paths) > 0 && !s.cleaned
}

// BytesWritten returns the total number of bytes written to the source.
func (s *FileBodySource) BytesWritten() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bytesWritten
}

// Paths returns a copy of the ordered part paths.
func (s *FileBodySource) Paths() []string {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.paths))
	copy(out, s.paths)
	return out
}

// WriteTo merges all ordered parts into w.
func (s *FileBodySource) WriteTo(w io.Writer) (int64, error) {
	if s == nil || w == nil {
		return 0, nil
	}
	return writeFileBodyPathsTo(w, s.Paths())
}

func writeFileBodyPathsTo(w io.Writer, paths []string) (int64, error) {
	var totalWritten int64
	wrote := false
	for _, path := range paths {
		file, errOpen := os.Open(path)
		if errOpen != nil {
			if os.IsNotExist(errOpen) {
				continue
			}
			return totalWritten, errOpen
		}
		if wrote {
			n, errWrite := io.WriteString(w, "\n")
			totalWritten += int64(n)
			if errWrite != nil {
				if errClose := file.Close(); errClose != nil {
					log.WithError(errClose).Warn("failed to close log part file")
				}
				return totalWritten, errWrite
			}
		}
		n, errCopy := io.Copy(w, file)
		totalWritten += n
		if errClose := file.Close(); errClose != nil {
			log.WithError(errClose).Warn("failed to close log part file")
			if errCopy == nil {
				errCopy = errClose
			}
		}
		if errCopy != nil {
			return totalWritten, errCopy
		}
		wrote = true
	}
	return totalWritten, nil
}

// Bytes merges all ordered parts into memory.
func (s *FileBodySource) Bytes() ([]byte, error) {
	if s == nil {
		return nil, nil
	}
	paths := s.Paths()
	if len(paths) == 0 {
		return nil, nil
	}
	var totalSize int64
	existingParts := 0
	for _, path := range paths {
		info, errStat := os.Stat(path)
		if errStat != nil {
			continue
		}
		if info.Size() > 0 {
			totalSize += info.Size()
		}
		existingParts++
	}
	if existingParts > 1 {
		totalSize += int64(existingParts - 1)
	}
	var buf *bytes.Buffer
	if totalSize > 0 {
		// Reserve bytes.MinRead extra capacity so bytes.Buffer.ReadFrom hits EOF
		// without triggering a 2x reallocation after reading the final byte.
		maxInt := int64(int(^uint(0) >> 1))
		if totalSize <= maxInt-bytes.MinRead {
			buf = bytes.NewBuffer(make([]byte, 0, int(totalSize)+bytes.MinRead))
		}
	}
	if buf == nil {
		buf = &bytes.Buffer{}
	}
	if _, errWrite := writeFileBodyPathsTo(buf, paths); errWrite != nil {
		return nil, errWrite
	}
	return buf.Bytes(), nil
}

// Cleanup removes all temp detail parts and their directory.
func (s *FileBodySource) Cleanup() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.cleaned {
		s.mu.Unlock()
		return nil
	}
	paths := make([]string, len(s.paths))
	copy(paths, s.paths)
	dir := s.dir
	s.paths = nil
	s.cleaned = true
	s.mu.Unlock()

	var firstErr error
	for _, path := range paths {
		if errRemove := os.Remove(path); errRemove != nil && !os.IsNotExist(errRemove) && firstErr == nil {
			firstErr = errRemove
		}
	}
	if dir != "" {
		if errRemove := os.RemoveAll(dir); errRemove != nil && firstErr == nil {
			firstErr = errRemove
		}
	}
	return firstErr
}

func cleanupFileBodySources(sources ...*FileBodySource) {
	for _, source := range sources {
		if source == nil {
			continue
		}
		if errCleanup := source.Cleanup(); errCleanup != nil {
			log.WithError(errCleanup).Warn("failed to clean up log part files")
		}
	}
}
