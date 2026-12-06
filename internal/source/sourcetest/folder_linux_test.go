package sourcetest

import "testing"

// The second source of the tests passes the same suite.
func TestFolderConformance(t *testing.T) {
	Run(t, Plugin{ID: FolderID, Impl: &FolderImpl{}, Server: NewServer(t, Folder, "example-org/example-recipe")})
}
