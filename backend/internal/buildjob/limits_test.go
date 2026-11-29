package buildjob

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/priyanshjhaa/Sprout/backend/internal/artifact"
	"github.com/priyanshjhaa/Sprout/backend/internal/source"
)

// TestSizeLimitsAgree guards the one number that three layers each enforce:
// a release the build accepts must fit the artifact store, and the store's
// largest blob must fit the database's artifact_bytes check.
func TestSizeLimitsAgree(t *testing.T) {
	if source.ArtifactLimits.ArchiveBytes != source.MaxArtifactBytes {
		t.Fatalf("artifact limits use %d, not MaxArtifactBytes", source.ArtifactLimits.ArchiveBytes)
	}
	if artifact.MaxBytes != source.MaxArtifactBytes || artifact.MaxBytes < source.MaxArchiveBytes {
		t.Fatalf("store holds %d; releases need %d and uploads %d", artifact.MaxBytes, source.MaxArtifactBytes, source.MaxArchiveBytes)
	}
	schema, err := os.ReadFile("../../database/schema.ts")
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("artifactBytes} between 1 and %d)", artifact.MaxBytes); !strings.Contains(string(schema), want) {
		t.Fatalf("database/schema.ts does not allow artifacts up to %d bytes", artifact.MaxBytes)
	}
}
