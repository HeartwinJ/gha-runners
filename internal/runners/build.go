package runners

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"

	"github.com/HeartwinJ/gha-runners/runner"
)

// LabelRunnerVersion is set on runner images to the actions/runner version they contain.
const LabelRunnerVersion = "io.gha-runners.runner-version"

// buildDirPrefix starts the names of build context directories in the state volume.
const buildDirPrefix = "build-"

// ImageRunnerVersion returns the actions/runner version of an image ("" if unknown) and whether the
// image exists.
func (d *Docker) ImageRunnerVersion(ctx context.Context, ref string) (string, bool) {
	img, err := d.api.ImageInspect(ctx, ref)
	if err != nil {
		return "", false
	}
	if img.Config == nil {
		return "", true
	}
	return img.Config.Labels[LabelRunnerVersion], true
}

// ImageMissing reports whether an image is certainly not on the host (false if Docker can't tell).
func (d *Docker) ImageMissing(ctx context.Context, ref string) bool {
	_, err := d.api.ImageInspect(ctx, ref)
	return dockerclient.IsErrNotFound(err)
}

// KeepImage holds an image with a container that is never started, because `docker image prune -a`
// deletes images no container uses. It then drops the containers that held other images.
func (d *Docker) KeepImage(ctx context.Context, ref string) error {
	img, err := d.api.ImageInspect(ctx, ref)
	if err != nil {
		return err
	}
	holds := img.ID + " " + ref // the ID too: a redeploy can move the tag to a new image
	list, err := d.api.ContainerList(ctx, container.ListOptions{All: true, Filters: filters.NewArgs(
		filters.Arg("label", LabelManaged+"=true"),
		filters.Arg("label", LabelRole+"="+roleKeep),
		filters.Arg("label", LabelScaleSet+"="+d.cfg.ScaleSetName))})
	if err != nil {
		return err
	}
	held := false
	var stale []string
	for _, ct := range list {
		if !held && ct.Labels[LabelKeeps] == holds {
			held = true
		} else {
			stale = append(stale, ct.ID)
		}
	}
	if !held {
		labels := d.labels(roleKeep, "")
		labels[LabelKeeps] = holds
		if _, err := d.api.ContainerCreate(ctx, &container.Config{Image: ref, Entrypoint: []string{"true"}, Labels: labels},
			&container.HostConfig{NetworkMode: "none"}, nil, nil,
			d.cfg.ScaleSetName+"-keep-image-"+strconv.FormatInt(time.Now().UnixNano(), 36)); err != nil {
			return err
		}
	}
	for _, id := range stale {
		if err := d.Remove(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// ImageCreated returns when an image was built.
func (d *Docker) ImageCreated(ctx context.Context, ref string) (time.Time, bool) {
	img, err := d.api.ImageInspect(ctx, ref)
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.Parse(time.RFC3339Nano, img.Created)
	return t, err == nil
}

// BuildRunnerImage builds the runner image for an actions/runner version and tags it. The build runs
// in a short-lived container with the Docker CLI (BuildKit), which reads the build context from the
// controller's state volume and talks to the host's Docker engine. Returns the build output.
func (d *Docker) BuildRunnerImage(ctx context.Context, runnerVersion, tag string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Minute)
	defer cancel()
	// Write the embedded build context into the state volume.
	sub := buildDirPrefix + strconv.FormatInt(time.Now().Unix(), 36)
	dir := filepath.Join(d.cfg.StateDir, sub)
	defer os.RemoveAll(dir)
	if err := fs.WalkDir(runner.Files, ".", func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		b, err := runner.Files.ReadFile(p)
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, "runner", p)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, b, 0o644)
	}); err != nil {
		return "", fmt.Errorf("write build context: %w", err)
	}

	if _, err := d.api.ImageInspect(ctx, d.cfg.BuilderImage); err != nil {
		rc, err := d.api.ImagePull(ctx, d.cfg.BuilderImage, image.PullOptions{})
		if err != nil {
			return "", fmt.Errorf("pull builder image: %w", err)
		}
		_, _ = io.Copy(io.Discard, rc)
		_ = rc.Close()
	}
	ctxDir := "/state/" + sub
	created, err := d.api.ContainerCreate(ctx, &container.Config{
		Image:  d.cfg.BuilderImage,
		Cmd:    []string{"sh", "-c", builderScript, "builder", runnerVersion, ctxDir, tag},
		Env:    []string{"DOCKER_CONFIG=/state/docker-config"},
		Labels: map[string]string{LabelManaged: "true", LabelRole: roleBuilder},
	}, &container.HostConfig{
		Binds:  []string{"/var/run/docker.sock:/var/run/docker.sock"},
		Mounts: []mount.Mount{{Type: mount.TypeVolume, Source: d.cfg.StateVolume, Target: "/state"}},
	}, nil, nil, "")
	if err != nil {
		return "", fmt.Errorf("create builder container: %w", err)
	}
	defer func() { _ = d.Remove(context.WithoutCancel(ctx), created.ID) }()
	if err := d.api.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return "", fmt.Errorf("start builder container: %w", err)
	}
	waitC, errC := d.api.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	var code int64
	select {
	case w := <-waitC:
		code = w.StatusCode
	case err := <-errC:
		return "", fmt.Errorf("image build: %w", err)
	}
	out, _ := d.logs(context.WithoutCancel(ctx), created.ID)
	if code != 0 {
		return out, fmt.Errorf("image build failed (exit %d): %s", code, lastLines(out, 5))
	}
	return out, nil
}

// builderScript builds in a dedicated BuildKit builder ("gha-runners", docker-container driver), so
// its build cache is separate from the host's default builder and can be capped without touching
// other projects' cache. The builder's config lives in the state volume (DOCKER_CONFIG); its
// BuildKit container is stopped after each build. --no-cache: with cached layers a rebuild would
// install no package updates and return the old image, creation date included. Args: runner version, context dir, tag.
const builderScript = `set -e
docker buildx inspect gha-runners >/dev/null 2>&1 || docker buildx create --name gha-runners --driver docker-container >/dev/null
docker buildx build --builder gha-runners --no-cache --pull --load --progress=plain \
  --build-arg RUNNER_VERSION="$1" -f "$2/runner/Containerfile" -t "$3" "$2"
docker buildx prune --builder gha-runners --force --max-used-space 4gb >/dev/null 2>&1 \
  || docker buildx prune --builder gha-runners --force --keep-storage 4gb >/dev/null 2>&1 || true
docker buildx stop gha-runners >/dev/null 2>&1 || true`

// RunnerImages lists the tags of all runner images on the host.
func (d *Docker) RunnerImages(ctx context.Context) ([]string, error) {
	list, err := d.api.ImageList(ctx, image.ListOptions{Filters: filters.NewArgs(
		filters.Arg("label", LabelManaged+"=true"), filters.Arg("label", LabelRunnerVersion))})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, img := range list {
		out = append(out, img.RepoTags...)
	}
	return out, nil
}

// RemoveImage removes an image tag; errors (e.g. still in use) are returned for logging only.
func (d *Docker) RemoveImage(ctx context.Context, ref string) error {
	_, err := d.api.ImageRemove(ctx, ref, image.RemoveOptions{PruneChildren: true})
	return err
}

// FollowLogs streams a container's output from its last tail lines until the container stops or
// ctx ends. Close the reader when done.
func (d *Docker) FollowLogs(ctx context.Context, id string, tail int) (io.ReadCloser, error) {
	rc, err := d.api.ContainerLogs(ctx, id, container.LogsOptions{ShowStdout: true, ShowStderr: true, Follow: true, Tail: strconv.Itoa(tail)})
	if err != nil {
		return nil, err
	}
	pr, pw := io.Pipe()
	go func() {
		_, err := stdcopy.StdCopy(pw, pw, rc)
		_ = rc.Close()
		_ = pw.CloseWithError(err)
	}()
	return struct {
		io.Reader
		io.Closer
	}{pr, closers{pr, rc}}, nil
}

type closers []io.Closer

func (cs closers) Close() error {
	for _, c := range cs {
		_ = c.Close()
	}
	return nil
}

// ReadImageFile reads one file from an image without running it (create a container, copy, remove).
func (d *Docker) ReadImageFile(ctx context.Context, ref, path string) (string, error) {
	created, err := d.api.ContainerCreate(ctx, &container.Config{Image: ref, Entrypoint: []string{"true"},
		Labels: map[string]string{LabelManaged: "true", LabelRole: roleInspect}}, &container.HostConfig{NetworkMode: "none"}, nil, nil, "")
	if err != nil {
		return "", err
	}
	defer func() { _ = d.Remove(context.WithoutCancel(ctx), created.ID) }()
	rc, _, err := d.api.CopyFromContainer(ctx, created.ID, path)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	if _, err := tr.Next(); err != nil {
		return "", err
	}
	b, err := io.ReadAll(io.LimitReader(tr, 1<<20))
	return string(b), err
}
