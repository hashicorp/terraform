// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"os"
	"path/filepath"

	"github.com/hashicorp/go-slug/sourceaddrs"
	"github.com/hashicorp/go-slug/sourcebundle"
)

// ReadSourceFile returns the content of the configuration file that a
// diagnostic's source range refers to, so that diagnostics can be rendered
// with a source snippet.
func ReadSourceFile(filename string) ([]byte, error) {
	source, err := sourceaddrs.ParseFinalSource(filename)
	if err != nil {
		// Diagnostics for local files use plain relative filenames, which
		// aren't valid source addresses.
		return os.ReadFile(filepath.FromSlash(filename))
	}
	if local, ok := source.(sourceaddrs.LocalSource); ok {
		return os.ReadFile(filepath.FromSlash(local.RelativePath()))
	}

	bundle, err := sourcebundle.OpenDir(SourceBundleDir)
	if err != nil {
		return nil, err
	}
	path, err := bundle.LocalPathForSource(source)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}
