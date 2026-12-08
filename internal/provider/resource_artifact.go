package provider

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"chainguard.dev/apko/pkg/apk/apk"
	"chainguard.dev/apko/pkg/apk/expandapk"
	"chainguard.dev/apko/pkg/build"
	apkotypes "chainguard.dev/apko/pkg/build/types"
	"chainguard.dev/apko/pkg/tarfs"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	ggcrtypes "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
)

const (
	emptyConfigType ggcrtypes.MediaType = "application/vnd.oci.empty.v1+json"
	// maxArtifactFileBytes bounds the one file read into memory.
	maxArtifactFileBytes = 256 << 20
)

var _ resource.Resource = &ArtifactResource{}

func NewArtifactResource() resource.Resource {
	return &ArtifactResource{}
}

type ArtifactResource struct {
	popts ProviderOpts
}

type ArtifactResourceModel struct {
	Repo           types.String `tfsdk:"repo"`
	PackageName    types.String `tfsdk:"package_name"`
	PackageVersion types.String `tfsdk:"package_version"`
	PackageArch    types.String `tfsdk:"package_arch"`
	Path           types.String `tfsdk:"path"`
	ArtifactType   types.String `tfsdk:"artifact_type"`
	MediaType      types.String `tfsdk:"media_type"`
	Annotations    types.Map    `tfsdk:"annotations"`
	Ref            types.String `tfsdk:"ref"`
	FileDigest     types.String `tfsdk:"file_digest"`
}

func (r *ArtifactResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_artifact"
}

func (r *ArtifactResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	popts, ok := req.ProviderData.(*ProviderOpts)
	if !ok || popts == nil {
		resp.Diagnostics.AddError("Client Error", fmt.Sprintf("invalid provider data: %v", req.ProviderData))
		return
	}
	r.popts = *popts
}

func (r *ArtifactResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Publishes one file from an APK package as an OCI artifact. " +
			"The manifest has the given artifact type, an empty config, and one layer holding the file's bytes as they are in the package. " +
			"The same package and inputs give the same digest.",
		Attributes: map[string]schema.Attribute{
			"repo": schema.StringAttribute{
				MarkdownDescription: "The OCI repository the artifact is pushed to.",
				Required:            true,
			},
			"package_name": schema.StringAttribute{
				MarkdownDescription: "The package that holds the file. It is looked up in the provider's repositories.",
				Required:            true,
			},
			"package_version": schema.StringAttribute{
				MarkdownDescription: "The package version. A bare version such as `1.2.3-r0` is matched exactly. A version that starts with an APK operator is used as that constraint, so `~1.2.3` takes the newest release of 1.2.3. The newest version is used when it is not set.",
				Optional:            true,
			},
			"package_arch": schema.StringAttribute{
				MarkdownDescription: "The architecture of the package to fetch. Defaults to the provider's first default architecture, then to the host's.",
				Optional:            true,
			},
			"path": schema.StringAttribute{
				MarkdownDescription: "The file inside the package, such as `usr/share/java/app.jar`. It must be a regular file.",
				Required:            true,
			},
			"artifact_type": schema.StringAttribute{
				MarkdownDescription: "The manifest's `artifactType`.",
				Required:            true,
			},
			"media_type": schema.StringAttribute{
				MarkdownDescription: "The media type of the layer that holds the file.",
				Required:            true,
			},
			"annotations": schema.MapAttribute{
				MarkdownDescription: "Annotations on the manifest. The provider's default annotations are not added.",
				Optional:            true,
				ElementType:         basetypes.StringType{},
			},
			"ref": schema.StringAttribute{
				MarkdownDescription: "The pushed artifact, as `repo@sha256:...`.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"file_digest": schema.StringAttribute{
				MarkdownDescription: "The sha256 digest of the file, which is also the layer's digest.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *ArtifactResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data ArtifactResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.publish(ctx, &data); err != nil {
		resp.Diagnostics.AddError("Publishing the artifact", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// Read keeps the state as it is: the artifact is addressed by digest, so a
// reference that was pushed cannot come to mean other content.
func (r *ArtifactResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data ArtifactResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *ArtifactResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var data ArtifactResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if err := r.publish(ctx, &data); err != nil {
		resp.Diagnostics.AddError("Publishing the artifact", err.Error())
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// Delete only forgets the artifact. Registries rarely allow deletion, and a
// published digest may be in use.
func (r *ArtifactResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
}

func (r *ArtifactResource) publish(ctx context.Context, data *ArtifactResourceModel) error {
	repo, err := name.NewRepository(data.Repo.ValueString())
	if err != nil {
		return fmt.Errorf("parsing repo: %w", err)
	}
	annotations := map[string]string{}
	if !data.Annotations.IsNull() && !data.Annotations.IsUnknown() {
		if diags := data.Annotations.ElementsAs(ctx, &annotations, false); diags.HasError() {
			return fmt.Errorf("reading annotations: %v", diags)
		}
	}

	arch := data.PackageArch.ValueString()
	if arch == "" && len(r.popts.archs) > 0 {
		arch = r.popts.archs[0]
	}
	file, err := fetchPackageFile(ctx, r.popts, data.PackageName.ValueString(), data.PackageVersion.ValueString(), arch, data.Path.ValueString())
	if err != nil {
		return err
	}

	art, err := newArtifact(file, path.Base(data.Path.ValueString()), data.ArtifactType.ValueString(), data.MediaType.ValueString(), annotations)
	if err != nil {
		return err
	}
	ref := repo.Digest(art.digest.String())
	if err := retry(ctx, longBackoff, func(ctx context.Context) error {
		ropts := append([]remote.Option{remote.WithContext(ctx)}, r.popts.ropts...)
		for _, l := range []v1.Layer{art.config, art.layer} {
			if err := remote.WriteLayer(repo, l, ropts...); err != nil {
				return err
			}
		}
		return remote.Put(ref, art, ropts...)
	}); err != nil {
		return fmt.Errorf("pushing %s: %w", ref, err)
	}

	data.Ref = types.StringValue(ref.String())
	data.FileDigest = types.StringValue(art.fileDigest.String())
	return nil
}

// artifact is a manifest with its two blobs. It is pushed as raw bytes so the
// digest is of exactly what newArtifact wrote.
type artifact struct {
	raw           []byte
	digest        v1.Hash
	fileDigest    v1.Hash
	config, layer v1.Layer
}

func (a *artifact) RawManifest() ([]byte, error)            { return a.raw, nil }
func (a *artifact) MediaType() (ggcrtypes.MediaType, error) { return ggcrtypes.OCIManifestSchema1, nil }

// newArtifact builds the manifest for one file. title is the layer's
// org.opencontainers.image.title, the file name a client unpacks it to.
func newArtifact(file []byte, title, artifactType, mediaType string, annotations map[string]string) (*artifact, error) {
	if artifactType == "" || mediaType == "" {
		return nil, errors.New("artifact_type and media_type must be set")
	}
	config := static.NewLayer([]byte("{}"), emptyConfigType)
	layer := static.NewLayer(file, ggcrtypes.MediaType(mediaType))

	descriptor := func(l v1.Layer, t ggcrtypes.MediaType) (v1.Descriptor, error) {
		digest, err := l.Digest()
		if err != nil {
			return v1.Descriptor{}, err
		}
		size, err := l.Size()
		return v1.Descriptor{MediaType: t, Digest: digest, Size: size}, err
	}
	configDesc, err := descriptor(config, emptyConfigType)
	if err != nil {
		return nil, err
	}
	layerDesc, err := descriptor(layer, ggcrtypes.MediaType(mediaType))
	if err != nil {
		return nil, err
	}
	layerDesc.Annotations = map[string]string{"org.opencontainers.image.title": title}

	m := v1.Manifest{
		SchemaVersion: 2,
		MediaType:     ggcrtypes.OCIManifestSchema1,
		ArtifactType:  artifactType,
		Config:        configDesc,
		Layers:        []v1.Descriptor{layerDesc},
	}
	if len(annotations) > 0 {
		m.Annotations = annotations
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	digest, _, err := v1.SHA256(strings.NewReader(string(raw)))
	if err != nil {
		return nil, err
	}
	return &artifact{raw: raw, digest: digest, fileDigest: layerDesc.Digest, config: config, layer: layer}, nil
}

// fetchPackageFile resolves pkg in the provider's repositories, checks its
// signature as any apko build does, and returns the bytes of one file in it.
func fetchPackageFile(ctx context.Context, popts ProviderOpts, pkg, version, arch, file string) ([]byte, error) {
	want := pkg
	if version != "" {
		if !strings.ContainsAny(version[:1], "=<>~") {
			version = "=" + version
		}
		want = pkg + version
	}
	opts := []build.Option{
		build.WithImageConfiguration(apkotypes.ImageConfiguration{
			Contents: apkotypes.ImageContents{Packages: []string{want}},
		}),
		build.WithCache("", false, popts.cache),
		build.WithExtraKeys(popts.keyring),
		build.WithExtraRepos(popts.repositories),
		build.WithExtraBuildRepos(popts.buildRespositories),
		build.WithSizeLimits(toSizeLimits(popts.sizeLimits)),
		build.WithTransport(popts.transport),
	}
	if arch != "" {
		opts = append(opts, build.WithArch(apkotypes.ParseArchitecture(arch)))
	}
	bc, err := build.New(ctx, tarfs.New(), opts...)
	if err != nil {
		return nil, fmt.Errorf("setting up the package lookup: %w", err)
	}
	pkgs, conflicts, err := bc.APK().ResolveWorld(ctx)
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", want, err)
	}
	if len(conflicts) > 0 {
		return nil, fmt.Errorf("resolving %s: conflicts: %v", want, conflicts)
	}
	var found *apk.RepositoryPackage
	for _, p := range pkgs {
		if p.Name == pkg {
			found = p
			break
		}
	}
	if found == nil {
		return nil, fmt.Errorf("%s resolved to no package of that name", want)
	}

	rc, err := bc.APK().FetchPackage(ctx, found)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", want, err)
	}
	defer rc.Close()
	parts, err := expandapk.Split(rc)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", want, err)
	}
	gr, err := gzip.NewReader(parts[len(parts)-1])
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", want, err)
	}
	defer gr.Close()

	clean := strings.TrimPrefix(path.Clean(file), "/")
	tr := tar.NewReader(gr)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s has no file %s", found.Filename(), clean)
		}
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", want, err)
		}
		if strings.TrimPrefix(path.Clean(hdr.Name), "/") != clean {
			continue
		}
		if hdr.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("%s in %s is not a regular file", clean, found.Filename())
		}
		if hdr.Size > maxArtifactFileBytes {
			return nil, fmt.Errorf("%s in %s is %d bytes, more than the %d allowed", clean, found.Filename(), hdr.Size, maxArtifactFileBytes)
		}
		data, err := io.ReadAll(io.LimitReader(tr, hdr.Size))
		if err != nil {
			return nil, fmt.Errorf("reading %s from %s: %w", clean, found.Filename(), err)
		}
		return data, nil
	}
}
