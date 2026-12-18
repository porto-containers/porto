package sqnsl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/porto-containers/porto/internal/app"
)

var errSQLiteFound = errors.New("SQLite database found")

var sqliteExtensions = map[string]bool{
	".db":       true,
	".sqlite":   true,
	".sqlite3":  true,
	".sqlitedb": true,
}

var ignoredDirectories = map[string]bool{
	".git":         true,
	"dist":         true,
	"node_modules": true,
	"target":       true,
	"vendor":       true,
}

func ProjectPathsWithSQLite(projects []app.Project) ([]string, error) {
	paths := make([]string, 0, len(projects))
	for _, project := range projects {
		found, err := HasSQLiteDatabase(project.Path)
		if err != nil {
			return nil, fmt.Errorf("scan %s for SQLite databases: %w", project.Name, err)
		}
		if found {
			paths = append(paths, project.Path)
		}
	}
	return paths, nil
}

func HasSQLiteDatabase(root string) (bool, error) {
	if root == "" {
		return false, errors.New("SQLite project root is empty")
	}
	found := false
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return sqliteDiscoveryError(walkErr)
		}
		if entry.IsDir() {
			if path != root && ignoredDirectories[entry.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		if !sqliteExtensions[strings.ToLower(filepath.Ext(entry.Name()))] {
			return nil
		}
		valid, err := hasSQLiteHeader(path)
		if err != nil {
			return sqliteDiscoveryError(err)
		}
		if valid {
			found = true
			return errSQLiteFound
		}
		return nil
	})
	if err != nil && !errors.Is(err, errSQLiteFound) {
		return false, err
	}
	return found, nil
}

func sqliteDiscoveryError(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		log.Printf("skip missing path during SQLite discovery: %v", err)
		return nil
	}
	return err
}

func hasSQLiteHeader(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	header := make([]byte, 16)
	if _, err := io.ReadFull(file, header); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return false, nil
		}
		return false, err
	}
	return bytes.Equal(header, []byte("SQLite format 3\x00")), nil
}
