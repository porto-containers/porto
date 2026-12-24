package inference

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	maxHeaderBytes  = 256 << 20
	maxHeaderString = 1 << 20

	ggufString = 8
	ggufArray  = 9
)

// ggufSizes maps the fixed-size GGUF value types to their width in bytes.
var ggufSizes = map[uint32]uint64{0: 1, 1: 1, 2: 2, 3: 2, 4: 4, 5: 4, 6: 4, 7: 1, 10: 8, 11: 8, 12: 8}

type headerResult struct {
	size     int64
	modified time.Time
	mtp      *bool
}

// headers keeps results per path, because the Inference page lists models every two seconds.
var headers sync.Map

// embeddedMTP reports whether ds4 accepts --mtp for a model file, or nil when the header does not tell.
func embeddedMTP(path string) *bool {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	if cached, ok := headers.Load(path); ok {
		if result := cached.(headerResult); result.size == info.Size() && result.modified.Equal(info.ModTime()) {
			return result.mtp
		}
	}
	result := headerResult{size: info.Size(), modified: info.ModTime()}
	if supported, err := readMTP(path); err != nil {
		log.Printf("read GGUF header of %s: %v", path, err)
	} else {
		result.mtp = &supported
	}
	headers.Store(path, result)
	return result.mtp
}

func readMTP(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	reader := &ggufReader{bufio.NewReader(io.LimitReader(file, maxHeaderBytes))}
	var header struct {
		Magic           [4]byte
		Version         uint32
		Tensors, Values uint64
	}
	if err := binary.Read(reader, binary.LittleEndian, &header); err != nil {
		return false, err
	}
	if string(header.Magic[:]) != "GGUF" || header.Version < 2 {
		return false, errors.New("not a supported GGUF file")
	}
	architecture, layers := "", map[string]uint64{}
	for range header.Values {
		key, err := reader.text()
		if err != nil {
			return false, err
		}
		kind, err := reader.number(4)
		if err != nil {
			return false, err
		}
		switch {
		case key == "general.architecture" && kind == ggufString:
			if architecture, err = reader.text(); err != nil {
				return false, err
			}
			// ds4 runs DeepSeek drafts only from a separate support file, never with --mtp.
			if strings.HasPrefix(architecture, "deepseek") {
				return false, nil
			}
		case strings.HasSuffix(key, ".nextn_predict_layers") && kind != ggufString && kind != ggufArray:
			if layers[key], err = reader.number(ggufSizes[uint32(kind)]); err != nil {
				return false, err
			}
		default:
			if err := reader.skip(uint32(kind)); err != nil {
				return false, fmt.Errorf("skip %q: %w", key, err)
			}
		}
		if count, ok := layers[architecture+".nextn_predict_layers"]; ok {
			return count > 0, nil
		}
	}
	if architecture == "" {
		return false, errors.New("the file does not name its architecture")
	}
	return false, nil
}

type ggufReader struct{ *bufio.Reader }

func (r *ggufReader) number(size uint64) (uint64, error) {
	if size == 0 || size > 8 {
		return 0, errors.New("unknown value type")
	}
	var buffer [8]byte
	if _, err := io.ReadFull(r, buffer[:size]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(buffer[:]), nil
}

func (r *ggufReader) text() (string, error) {
	length, err := r.number(8)
	if err != nil {
		return "", err
	}
	if length > maxHeaderString {
		return "", errors.New("string is too long")
	}
	buffer := make([]byte, length)
	_, err = io.ReadFull(r, buffer)
	return string(buffer), err
}

func (r *ggufReader) discard(length uint64) error {
	if length > maxHeaderBytes {
		return errors.New("value is too long")
	}
	_, err := r.Discard(int(length))
	return err
}

func (r *ggufReader) skip(kind uint32) error {
	count := uint64(1)
	if kind == ggufArray {
		element, err := r.number(4)
		if err != nil {
			return err
		}
		if count, err = r.number(8); err != nil {
			return err
		}
		if count > maxHeaderBytes {
			return errors.New("array is too long")
		}
		kind = uint32(element)
	}
	if kind != ggufString {
		size := ggufSizes[kind]
		if size == 0 {
			return errors.New("unknown value type")
		}
		return r.discard(count * size)
	}
	for range count {
		length, err := r.number(8)
		if err != nil {
			return err
		}
		if err := r.discard(length); err != nil {
			return err
		}
	}
	return nil
}
