package pfcheck

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

const (
	// ModelRepo is the default HuggingFace repository hosting the GGUF model.
	ModelRepo = "LocalAI-io/privacy-filter-multilingual-GGUF"
	// ModelFile is the default GGUF filename within ModelRepo. The q8 build
	// (MoE expert weights in Q8_0, everything else f16) produces the same
	// detections as the f16 build at about 2.3x the speed and 60% of the size.
	ModelFile = "privacy-filter-multilingual-q8.gguf"
	// ModelRevision is the ModelRepo commit the default model is downloaded
	// from, so an upstream change cannot silently swap the model.
	ModelRevision = "97a8fa7afd35eee8578594cbb6d4c8662faaba06"
	// ModelSHA256 is the expected SHA-256 of ModelFile at ModelRevision.
	ModelSHA256 = "968135172ba8202374b4c3bd7d353e100c8fc574035da793fa4d13ca441319b7"
	// modelMinSize is a sanity lower bound (~1.3 GB) used to detect a
	// truncated or partial download. The default model is ~1.64 GB.
	modelMinSize = 1_300_000_000
)

// ModelSpec identifies a GGUF model to download: a HuggingFace repository and
// the GGUF filename within it. The model must use the openai-privacy-filter
// architecture for pfcheck/pf-cli to load it.
//
// When Repo and File name the default model (ModelRepo/ModelFile) and Revision
// is empty, the download is pinned to ModelRevision and verified against
// ModelSHA256. Any other model is fetched from Revision, or "main" when empty,
// and verified only if SHA256 is set.
type ModelSpec struct {
	// Repo is the HuggingFace repo, e.g. "LocalAI-io/privacy-filter-multilingual-GGUF".
	Repo string
	// File is the GGUF filename within Repo.
	File string
	// Revision is the repo commit, branch or tag to download from.
	Revision string
	// SHA256 is the expected hex SHA-256 of the downloaded file. Empty skips
	// verification.
	SHA256 string
}

// resolved fills in the pinned revision and checksum for the default model and
// defaults Revision to "main" for everything else.
func (s ModelSpec) resolved() ModelSpec {
	if s.Revision == "" && s.Repo == ModelRepo && s.File == ModelFile {
		s.Revision = ModelRevision
		if s.SHA256 == "" {
			s.SHA256 = ModelSHA256
		}
	}
	if s.Revision == "" {
		s.Revision = "main"
	}
	return s
}

// DefaultModelSpec returns the default model, applying the PFCHECK_MODEL_REPO
// and PFCHECK_MODEL_FILE environment overrides when set.
func DefaultModelSpec() ModelSpec {
	s := ModelSpec{Repo: ModelRepo, File: ModelFile}
	if v := os.Getenv("PFCHECK_MODEL_REPO"); v != "" {
		s.Repo = v
	}
	if v := os.Getenv("PFCHECK_MODEL_FILE"); v != "" {
		s.File = v
	}
	return s
}

// URL is the direct download URL for the model.
func (s ModelSpec) URL() string {
	r := s.resolved()
	return fmt.Sprintf("https://huggingface.co/%s/resolve/%s/%s", r.Repo, r.Revision, r.File)
}

// CachePath returns the path where this model is stored in the pfcheck cache.
// Distinct filenames let multiple models coexist.
func (s ModelSpec) CachePath() (string, error) {
	dir, err := CacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, s.File), nil
}

// ModelURL is the direct download URL for the default model.
func ModelURL() string {
	return DefaultModelSpec().URL()
}

// CacheDir returns the directory pfcheck uses to store the downloaded model
// and (optionally) the pf-cli binary. It honours PFCHECK_CACHE_DIR, falling
// back to <user-cache-dir>/pfcheck.
func CacheDir() (string, error) {
	if dir := os.Getenv("PFCHECK_CACHE_DIR"); dir != "" {
		return dir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("resolving user cache dir: %w", err)
	}
	return filepath.Join(base, "pfcheck"), nil
}

// DefaultModelPath returns the path where the default model is stored.
func DefaultModelPath() (string, error) {
	return DefaultModelSpec().CachePath()
}

// ProgressFunc reports download progress. total is -1 when the content length
// is unknown.
type ProgressFunc func(downloaded, total int64)

// EnsureModel returns the path to a usable copy of the default model,
// downloading it on first use. See EnsureModelSpec.
func EnsureModel(ctx context.Context, dest string, progress ProgressFunc) (string, error) {
	return EnsureModelSpec(ctx, DefaultModelSpec(), dest, progress)
}

// EnsureModelSpec returns the path to a usable copy of spec, downloading it on
// first use. When dest is empty, the destination is taken from PFCHECK_MODEL or
// else spec.CachePath(). If a valid model already exists at the destination it
// is returned without re-downloading. A fresh download is checked against the
// spec's SHA-256 (see ModelSpec) before it is moved into place. progress may be
// nil.
func EnsureModelSpec(ctx context.Context, spec ModelSpec, dest string, progress ProgressFunc) (string, error) {
	if dest == "" {
		// Allow overriding via env for both library and CLI callers.
		if env := os.Getenv("PFCHECK_MODEL"); env != "" {
			dest = env
		} else {
			var err error
			dest, err = spec.CachePath()
			if err != nil {
				return "", err
			}
		}
	}

	if err := validateModel(dest); err == nil {
		return dest, nil
	}

	r := spec.resolved()
	if err := downloadModel(ctx, r.URL(), dest, r.SHA256, progress); err != nil {
		return "", err
	}
	if err := validateModel(dest); err != nil {
		return "", fmt.Errorf("model invalid after download: %w", err)
	}
	return dest, nil
}

// validateModel checks that path looks like a complete GGUF model.
func validateModel(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("model not found at %q: %w", path, err)
	}
	if fi.IsDir() {
		return fmt.Errorf("model path %q is a directory", path)
	}
	if fi.Size() < modelMinSize {
		return fmt.Errorf("model at %q looks truncated (%d bytes)", path, fi.Size())
	}
	return nil
}

// downloadModel fetches url into dest via a temp file. When wantSHA256 is set,
// the download is rejected (and dest left untouched) unless it matches.
func downloadModel(ctx context.Context, url, dest, wantSHA256 string, progress ProgressFunc) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("creating cache dir: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if tok := os.Getenv("HF_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}

	client := &http.Client{Timeout: 0}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("downloading model: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading model: unexpected status %s", resp.Status)
	}

	// Download to a temp file alongside dest, then atomically rename.
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".pfcheck-model-*.part")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	var reader io.Reader = resp.Body
	if progress != nil {
		reader = &progressReader{r: resp.Body, total: resp.ContentLength, fn: progress}
	}

	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(tmp, h), reader); err != nil {
		tmp.Close()
		return fmt.Errorf("writing model: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing model file: %w", err)
	}
	if wantSHA256 != "" {
		if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA256 {
			return fmt.Errorf("downloaded model checksum mismatch: got sha256 %s, want %s", got, wantSHA256)
		}
	}

	if err := os.Rename(tmpName, dest); err != nil {
		return fmt.Errorf("finalising model: %w", err)
	}
	return nil
}

type progressReader struct {
	r          io.Reader
	total      int64
	downloaded int64
	fn         ProgressFunc
	lastReport time.Time
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	p.downloaded += int64(n)
	// Throttle reports to ~10/s to avoid spamming callers.
	if now := time.Now(); now.Sub(p.lastReport) > 100*time.Millisecond || err == io.EOF {
		p.lastReport = now
		p.fn(p.downloaded, p.total)
	}
	return n, err
}
