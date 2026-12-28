package docker

import (
	"context"
	"fmt"
	"strings"

	containerd "github.com/containerd/containerd/v2/client"
	coreimages "github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/errdefs"
	"github.com/containerd/platforms"
	"github.com/distribution/reference"
)

func canonicalImageReference(value string) (reference.Canonical, bool) {
	if !strings.Contains(value, "@") {
		return nil, false
	}
	named, err := reference.ParseNormalizedNamed(strings.TrimSpace(value))
	if err != nil {
		return nil, false
	}
	canonical, ok := named.(reference.Canonical)
	return canonical, ok
}

func sameImageRepository(value string, requested reference.Named) bool {
	named, err := reference.ParseNormalizedNamed(value)
	return err == nil && named.Name() == requested.Name()
}

func storedImageName(image Image) string {
	if image.Name != "" {
		return image.Name
	}
	if image.Tag != "" && image.Tag != "<none>" {
		return image.Repository + ":" + image.Tag
	}
	return image.Repository + "@" + image.Digest
}

// storedImageReferences lists the local names of the image a digest reference
// identifies. nerdctl only finds repository@digest when a record has that exact
// name, which images pulled by tag, built or loaded do not have. The digest
// decides the match; an exact record, then the requested tag, sort first.
// exact reports whether the first name is one of those two.
func (m *Manager) storedImageReferences(ctx context.Context, requested reference.Canonical) (names []string, exact bool, err error) {
	images, err := m.imagesWithTimeout(ctx, max(m.timeout, imageTransferTimeout))
	if err != nil {
		return nil, false, fmt.Errorf("resolve Porto image reference: %w", err)
	}
	tag := ""
	if tagged, ok := requested.(reference.Tagged); ok {
		tag = tagged.Tag()
	}
	var pinned, preferred, others []string
	for _, image := range images {
		if image.Digest != requested.Digest().String() || !sameImageRepository(image.Repository, requested) {
			continue
		}
		name := storedImageName(image)
		switch {
		case strings.Contains(name, "@"):
			pinned = append(pinned, name)
		case tag != "" && image.Tag == tag:
			preferred = append(preferred, name)
		default:
			others = append(others, name)
		}
	}
	names = append(append(pinned, preferred...), others...)
	return names, len(pinned)+len(preferred) > 0, nil
}

// storedImageReference returns a name nerdctl can find locally, or the
// normalized reference when no local image has the requested digest.
func (m *Manager) storedImageReference(ctx context.Context, value string) (string, error) {
	normalized := normalizeNerdctlReference(value)
	requested, ok := canonicalImageReference(value)
	if !ok || m.windows != nil {
		return normalized, nil
	}
	names, _, err := m.storedImageReferences(ctx, requested)
	if err != nil || len(names) == 0 {
		return normalized, err
	}
	return names[0], nil
}

// removableImageReference refuses to pick between several tags of one digest.
func (m *Manager) removableImageReference(ctx context.Context, value string) (string, error) {
	normalized := normalizeNerdctlReference(value)
	requested, ok := canonicalImageReference(value)
	if !ok || m.windows != nil {
		return normalized, nil
	}
	names, exact, err := m.storedImageReferences(ctx, requested)
	if err != nil || len(names) == 0 {
		return normalized, err
	}
	if !exact && len(names) > 1 {
		return "", fmt.Errorf("%w: image %q has several local tags (%s); remove one by tag", ErrConflict, value, strings.Join(names, ", "))
	}
	return names[0], nil
}

// localImageByDigest finds an image stored under another name of the requested
// repository, so a pinned image that is already complete is not pulled again.
func (r *grpcContainerRuntime) localImageByDigest(ctx context.Context, requested reference.Named, platform string) (containerd.Image, error) {
	canonical, ok := requested.(reference.Canonical)
	if !ok {
		return nil, errdefs.ErrNotFound
	}
	parsed, err := platforms.Parse(platform)
	if err != nil {
		return nil, fmt.Errorf("parse container platform %q: %w", platform, err)
	}
	candidates, err := r.client.ListImages(ctx, "target.digest=="+canonical.Digest().String())
	if err != nil {
		return nil, fmt.Errorf("list local images for %q: %w", requested, err)
	}
	for _, candidate := range candidates {
		if candidate.Target().Digest != canonical.Digest() || !sameImageRepository(candidate.Name(), requested) {
			continue
		}
		available, _, _, missing, err := coreimages.Check(ctx, r.client.ContentStore(), candidate.Target(), platforms.OnlyStrict(parsed))
		if err != nil && !errdefs.IsNotFound(err) {
			return nil, fmt.Errorf("check local image %q: %w", candidate.Name(), err)
		}
		if err == nil && available && len(missing) == 0 {
			return candidate, nil
		}
	}
	return nil, errdefs.ErrNotFound
}
