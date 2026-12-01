package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Stable codes for a rejected spawn workspace; the HTTP and socket routes
// surface them as the error code of a 400.
const (
	CodeInvalidWorkspace  = "invalid_workspace"
	CodeWorkspaceWithRepo = "workspace_with_repo"
)

// WorkspaceError is a spawn refused because of its workspace override.
type WorkspaceError struct {
	Code    string
	Message string
}

func (e *WorkspaceError) Error() string { return e.Message }

func invalidWorkspace(format string, args ...any) error {
	return &WorkspaceError{Code: CodeInvalidWorkspace, Message: fmt.Sprintf(format, args...)}
}

// ResolveLocalWorkspace validates a caller-supplied workspace folder: an
// absolute path to an existing directory. It returns the path with symlinks
// resolved, which is what the agent record keeps. The directory is the
// caller's own: nothing here creates it, and no agent removal ever deletes it.
func ResolveLocalWorkspace(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", invalidWorkspace("workspace must not be empty")
	}
	if !filepath.IsAbs(path) {
		return "", invalidWorkspace("workspace %q must be an absolute path", path)
	}
	resolved, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil {
		if os.IsNotExist(err) {
			return "", invalidWorkspace("workspace %q does not exist", path)
		}
		return "", invalidWorkspace("workspace %q cannot be resolved: %v", path, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", invalidWorkspace("workspace %q cannot be read: %v", path, err)
	}
	if !info.IsDir() {
		return "", invalidWorkspace("workspace %q is not a directory", path)
	}
	return resolved, nil
}
