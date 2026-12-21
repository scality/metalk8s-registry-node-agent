package filewatcher

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/scality/metalk8s-registry-node-agent/pkg/domain"
	"github.com/scality/metalk8s-registry-node-agent/pkg/infrastructure/storageprovider"
)

func TestStopWatchFilesDuringInitialScan(t *testing.T) {
	archivesLocation := t.TempDir()
	solutionsLocation := t.TempDir()
	for i := range 500 {
		name := filepath.Join(archivesLocation, fmt.Sprintf("solution-%d-1.0.0.iso", i))
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	logger := slog.New(slog.DiscardHandler)
	store := storageprovider.NewMockFileSystem(&storageprovider.MockFileOpts{Logger: logger})
	f := NewFileSystem(logger, store, archivesLocation, solutionsLocation)
	if err := f.Init(); err != nil {
		t.Fatal(err)
	}

	filenameChan := make(chan domain.FileEventDetails)
	stopped := make(chan struct{})
	go func() {
		for {
			select {
			case <-filenameChan:
			case <-stopped:
				return
			}
		}
	}()
	defer close(stopped)

	if err := f.StartWatchFiles(filenameChan); err != nil {
		t.Fatal(err)
	}
	if err := f.StopWatchFiles(); err != nil {
		t.Fatal(err)
	}
}
