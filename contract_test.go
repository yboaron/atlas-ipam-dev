package atlasipam_test

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"
)

// openapiSHA256 is the digest of the pinned, unmodified upstream OpenAPI file.
const openapiSHA256 = "9c44ab98df635d21c3332f3a0c0cbeba8237edf5a6e55c4463b74d9dba4350df"

func TestOpenAPIIsThePinnedUpstreamFile(t *testing.T) {
	b, err := os.ReadFile("api/openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	if got := hex.EncodeToString(h[:]); got != openapiSHA256 {
		t.Fatalf("api/openapi.yaml was modified: sha256 %s, want %s", got, openapiSHA256)
	}
}

func TestContractDocRecordsPin(t *testing.T) {
	b, err := os.ReadFile("CONTRACT.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	for _, want := range []string{
		"eff49d1be800fad372dade3d290255a4fe35a665",
		"https://github.com/ovn-kubernetes/ovn-kubernetes/blob/eff49d1be800fad372dade3d290255a4fe35a665/docs/okeps/okep-6831-external-ipam-plugin/openapi.yaml",
		"https://github.com/ovn-kubernetes/ovn-kubernetes/blob/eff49d1be800fad372dade3d290255a4fe35a665/docs/okeps/okep-6831-external-ipam-plugin/okep-6831-external-ipam-plugin.md",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("CONTRACT.md does not mention %s", want)
		}
	}
}
