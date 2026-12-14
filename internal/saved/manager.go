package saved

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"github.com/BurntSushi/toml"

	"github.com/bearded-giant/cellar/helpers"
	"github.com/bearded-giant/cellar/helpers/logger"
	"github.com/bearded-giant/cellar/models"
)

const (
	SavedQueriesDirName       = "saved_queries"
	cellarConfigDirName       = "cellar"
	savedQueriesFileExtension = ".toml"
)

// GetAppConfigDir returns the application's configuration directory. App-free
// (inlined XDG resolution) so both binaries can persist saved queries.
func GetAppConfigDir() (string, error) {
	configDir := os.Getenv("XDG_CONFIG_HOME")
	if configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to get home directory: %w", err)
		}
		configDir = filepath.Join(home, ".config")
	}
	return filepath.Join(configDir, cellarConfigDirName), nil
}

// SanitizeFilename prepares a string to be used as a part of a filename.
// It replaces non-alphanumeric characters (except _, -, .) with underscores.
func SanitizeFilename(name string) string {
	if name == "" {
		return "default_connection" // Fallback for empty names
	}
	// Replace common problematic characters for filenames
	reg := regexp.MustCompile(`[<>:"/\\|?*\s]+`)
	sanitized := reg.ReplaceAllString(name, "_")

	// Further replace any remaining non-alphanumeric (excluding ., _, -)
	reg = regexp.MustCompile("[^a-zA-Z0-9_.-]+")
	sanitized = reg.ReplaceAllString(sanitized, "_")

	// Limit length to avoid issues with max filename length on some OS
	const maxLength = 100
	if len(sanitized) > maxLength {
		sanitized = sanitized[:maxLength]
	}
	return strings.ToLower(sanitized)
}

// GetSavedQueriesFilePath returns the path to the saved queries file for a specific connection.
func GetSavedQueriesFilePath(connectionIdentifier string) (string, error) {
	appConfigDir, err := GetAppConfigDir()
	if err != nil {
		return "", fmt.Errorf("failed to get app config dir: %w", err)
	}

	savedQueriesDirPath := filepath.Join(appConfigDir, SavedQueriesDirName)

	// Ensure the saved queries directory exists
	if err := os.MkdirAll(savedQueriesDirPath, 0o700); err != nil { // 0700: rwx for user only
		return "", fmt.Errorf("failed to create saved queries directory %s: %w", savedQueriesDirPath, err)
	}

	sanitizedIdentifier := SanitizeFilename(connectionIdentifier)
	if sanitizedIdentifier == "" {
		sanitizedIdentifier = "default_connection"
	}

	return filepath.Join(savedQueriesDirPath, sanitizedIdentifier+savedQueriesFileExtension), nil
}

// ReadSavedQueries reads the saved queries from the TOML file for a specific connection.
func ReadSavedQueries(connectionIdentifier string) ([]models.SavedQuery, error) {
	filePath, err := GetSavedQueriesFilePath(connectionIdentifier)
	if err != nil {
		return nil, err
	}
	logger.Info("Reading saved queries from file", map[string]any{"file": filePath})

	if _, err := os.Stat(filePath); os.IsNotExist(err) {
		return []models.SavedQuery{}, nil
	}

	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read saved queries file %s: %w", filePath, err)
	}

	if len(data) == 0 {
		return []models.SavedQuery{}, nil
	}

	var savedQueries struct {
		Queries []models.SavedQuery `toml:"queries"`
	}

	if err := toml.Unmarshal(data, &savedQueries); err != nil {
		return nil, fmt.Errorf("failed to unmarshal saved queries from %s: %w", filePath, err)
	}

	return savedQueries.Queries, nil
}

// writeMu serializes the read-modify-write cycles below.
var writeMu sync.Mutex

// SaveQuery saves a new query to the TOML file for a specific connection.
func SaveQuery(connectionIdentifier, name, query string) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	savedQueries, err := ReadSavedQueries(connectionIdentifier)
	if err != nil {
		return err
	}

	for _, q := range savedQueries {
		if q.Name == name {
			return fmt.Errorf("a query with the name '%s' already exists", name)
		}
	}

	newQuery := models.SavedQuery{Name: name, Query: query}
	savedQueries = append(savedQueries, newQuery)

	return writeSavedQueries(connectionIdentifier, savedQueries)
}

// UpdateSavedQuery overwrites an existing saved query's SQL by name (appending
// it if the name is not found), so re-saving an open query updates it in place.
func UpdateSavedQuery(connectionIdentifier, name, query string) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	savedQueries, err := ReadSavedQueries(connectionIdentifier)
	if err != nil {
		return err
	}
	for i := range savedQueries {
		if savedQueries[i].Name == name {
			savedQueries[i].Query = query
			return writeSavedQueries(connectionIdentifier, savedQueries)
		}
	}
	savedQueries = append(savedQueries, models.SavedQuery{Name: name, Query: query})
	return writeSavedQueries(connectionIdentifier, savedQueries)
}

// DeleteSavedQuery deletes a saved query from the TOML file for a specific connection.
func DeleteSavedQuery(connectionIdentifier, name string) error {
	writeMu.Lock()
	defer writeMu.Unlock()
	savedQueries, err := ReadSavedQueries(connectionIdentifier)
	if err != nil {
		return err
	}

	var newQueries []models.SavedQuery
	for _, q := range savedQueries {
		if q.Name != name {
			newQueries = append(newQueries, q)
		}
	}

	if len(newQueries) == len(savedQueries) {
		return fmt.Errorf("a query with the name '%s' does not exist", name)
	}

	return writeSavedQueries(connectionIdentifier, newQueries)
}

func writeSavedQueries(connectionIdentifier string, queries []models.SavedQuery) error {
	filePath, err := GetSavedQueriesFilePath(connectionIdentifier)
	if err != nil {
		return err
	}

	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(struct {
		Queries []models.SavedQuery `toml:"queries"`
	}{Queries: queries}); err != nil {
		return err
	}
	if err := helpers.WriteFileAtomic(filePath, buf.Bytes(), 0o600); err != nil {
		return fmt.Errorf("failed to write saved queries file %s: %w", filePath, err)
	}
	return nil
}
