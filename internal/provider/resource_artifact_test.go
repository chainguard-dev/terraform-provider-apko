package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"testing"

	ocitesting "github.com/chainguard-dev/terraform-provider-oci/testing"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The manifest is the one `oras push --artifact-type` writes for one file:
// an empty config and a single layer whose digest is the file's.
func TestNewArtifact(t *testing.T) {
	file := []byte("the file")
	a, err := newArtifact(file, "app.jar", "application/vnd.example.v1", "application/vnd.example.v1+jar",
		map[string]string{"dev.example.id": "one"})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(file)
	want := fmt.Sprintf(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",`+
		`"config":{"mediaType":"application/vnd.oci.empty.v1+json","size":2,"digest":"sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a"},`+
		`"layers":[{"mediaType":"application/vnd.example.v1+jar","size":8,"digest":"sha256:%s","annotations":{"org.opencontainers.image.title":"app.jar"}}],`+
		`"annotations":{"dev.example.id":"one"},"artifactType":"application/vnd.example.v1"}`, hex.EncodeToString(sum[:]))
	if string(a.raw) != want {
		t.Errorf("manifest:\n got %s\nwant %s", a.raw, want)
	}
	again, err := newArtifact(file, "app.jar", "application/vnd.example.v1", "application/vnd.example.v1+jar",
		map[string]string{"dev.example.id": "one"})
	if err != nil {
		t.Fatal(err)
	}
	if a.digest != again.digest {
		t.Errorf("the same inputs gave %s and then %s", a.digest, again.digest)
	}
	if _, err := newArtifact(file, "app.jar", "", "x", nil); err == nil {
		t.Error("an empty artifact type was accepted")
	}
}

func TestAccResourceApkoArtifact(t *testing.T) {
	repo, cleanup := ocitesting.SetupRepository(t, "test")
	defer cleanup()
	repostr := repo.String()

	config := func(path string) string {
		return fmt.Sprintf(`
provider "apko" {
  extra_repositories = ["https://packages.wolfi.dev/os"]
  extra_keyring      = ["https://packages.wolfi.dev/os/wolfi-signing.rsa.pub"]
  default_archs      = ["x86_64"]
}

resource "apko_artifact" "foo" {
  repo          = %q
  package_name  = "ca-certificates-bundle"
  package_version = ">20260101"
  path          = %q
  artifact_type = "application/vnd.example.bundle.v1"
  media_type    = "application/vnd.example.bundle.v1+pem"
  annotations = {
    "dev.example.id" = "bundle"
  }
}
`, repostr, path)
	}

	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config:      config("etc/ssl/certs/no-such-file"),
				ExpectError: regexp.MustCompile("has no file etc/ssl/certs/no-such-file"),
			},
			{
				Config: config("/etc/ssl/certs/ca-certificates.crt"),
				Check: resource.ComposeTestCheckFunc(
					resource.TestMatchResourceAttr("apko_artifact.foo", "ref", regexp.MustCompile("^"+repostr+"@sha256:")),
					func(s *terraform.State) error {
						attrs := s.RootModule().Resources["apko_artifact.foo"].Primary.Attributes
						ref, err := name.NewDigest(attrs["ref"])
						if err != nil {
							return err
						}
						desc, err := remote.Get(ref)
						if err != nil {
							return err
						}
						var m v1.Manifest
						if err := json.Unmarshal(desc.Manifest, &m); err != nil {
							return err
						}
						if m.ArtifactType != "application/vnd.example.bundle.v1" || len(m.Layers) != 1 ||
							string(m.Layers[0].MediaType) != "application/vnd.example.bundle.v1+pem" ||
							m.Layers[0].Annotations["org.opencontainers.image.title"] != "ca-certificates.crt" ||
							m.Annotations["dev.example.id"] != "bundle" || len(m.Annotations) != 1 {
							return fmt.Errorf("unexpected manifest: %s", desc.Manifest)
						}
						if m.Layers[0].Digest.String() != attrs["file_digest"] {
							return fmt.Errorf("file_digest is %s, the layer is %s", attrs["file_digest"], m.Layers[0].Digest)
						}
						layer, err := remote.Layer(ref.Context().Digest(m.Layers[0].Digest.String()))
						if err != nil {
							return err
						}
						rc, err := layer.Compressed()
						if err != nil {
							return err
						}
						defer rc.Close()
						got, err := io.ReadAll(rc)
						if err != nil {
							return err
						}
						// The layer is the file itself, not an archive of it.
						if sum := sha256.Sum256(got); "sha256:"+hex.EncodeToString(sum[:]) != attrs["file_digest"] ||
							!regexp.MustCompile(`^(#[^\n]*\n|\s)*-----BEGIN CERTIFICATE-----`).Match(got) {
							return fmt.Errorf("the layer is not the certificate bundle: %d bytes starting %q", len(got), got[:min(40, len(got))])
						}
						return nil
					},
				),
			},
		},
	})
}
