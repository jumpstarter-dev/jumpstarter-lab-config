package restore

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

type object = unstructured.Unstructured

const (
	jumpstarterAPI           = "jumpstarter.dev/v1alpha1"
	certManagerAPI           = "cert-manager.io/v1"
	kindJumpstarter          = "Jumpstarter"
	kindIssuer               = "Issuer"
	kindCertificate          = "Certificate"
	kindClient               = "Client"
	kindExporter             = "Exporter"
	kindExporterAccessPolicy = "ExporterAccessPolicy"
	kindLease                = "Lease"
	kindSecret               = "Secret"
)

var files = []struct{ file, api, kind string }{
	{"jumpstarter", "operator.jumpstarter.dev/v1alpha1", kindJumpstarter},
	{"issuers", certManagerAPI, kindIssuer},
	{"certificates", certManagerAPI, kindCertificate},
	{"clients", jumpstarterAPI, kindClient},
	{"exporters", jumpstarterAPI, kindExporter},
	{"exporteraccesspolicies", jumpstarterAPI, kindExporterAccessPolicy},
	{"leases", jumpstarterAPI, kindLease},
	{"secrets", "v1", kindSecret},
}

// Keep plaintext in memory unless the administrator explicitly requests extraction.
type Backup map[string][]byte

const maxSize = 512 << 20

func Open(ctx context.Context, path, key string) (Backup, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return readDirectory(path)
	}
	cmd := exec.CommandContext(ctx, "openssl", "enc", "-aes-256-cbc", "-d", "-salt",
		"-pbkdf2", "-iter", "100000", "-in", path, "-pass", "file:"+key)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	b, err := unpack(out)
	_ = out.Close()
	if waitErr := cmd.Wait(); waitErr != nil {
		if err != nil && err != io.EOF {
			return nil, fmt.Errorf("decrypt/unpack backup: %w", err)
		}
		return nil, fmt.Errorf("backup decryption failed: %w", waitErr)
	}
	return b, err
}

func unpack(r io.Reader) (Backup, error) {
	z, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = z.Close() }()
	limited := &io.LimitedReader{R: z, N: maxSize}
	tr := tar.NewReader(limited)
	b := Backup{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			_, err = io.Copy(io.Discard, limited)
			if err != nil || limited.N == 0 || len(b) == 0 {
				return nil, fmt.Errorf("corrupt, oversized or empty backup")
			}
			return b, nil
		}
		if err != nil {
			return nil, err
		}
		// macOS tar can add AppleDouble metadata alongside the YAML files.
		if h.Typeflag == tar.TypeDir || strings.HasPrefix(filepath.Base(h.Name), "._") {
			continue
		}
		if h.Typeflag != tar.TypeReg || !filepath.IsLocal(h.Name) || filepath.Clean(h.Name) != h.Name ||
			strings.Count(h.Name, "/") != 2 || !strings.HasSuffix(h.Name, ".yaml") || b[h.Name] != nil {
			return nil, fmt.Errorf("unexpected archive entry %q", h.Name)
		}
		b[h.Name], err = io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
	}
}

func readDirectory(dir string) (Backup, error) {
	b := Backup{}
	var size int64
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".yaml") {
			return err
		}
		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxSize-size {
			return fmt.Errorf("invalid or oversized backup file %s", path)
		}
		size += info.Size()
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		b[name], err = os.ReadFile(path)
		return err
	})
	return b, err
}

func (b Backup) Extract(dir string) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	for name, data := range b {
		if err := root.MkdirAll(filepath.Dir(name), 0700); err != nil {
			return err
		}
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(data)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	return nil
}

type inventory map[string][]*object

func (i inventory) find(kind, name string) *object {
	for _, o := range i[kind] {
		if o.GetName() == name {
			return o
		}
	}
	return nil
}

func (b Backup) decode(ns string) (inventory, string, error) {
	if len(validation.IsDNS1123Label(ns)) > 0 {
		return nil, "", fmt.Errorf("invalid namespace %q", ns)
	}
	var roots []string
	for path := range b {
		dir := filepath.Dir(path)
		if filepath.Base(dir) == ns && !slices.Contains(roots, dir) {
			roots = append(roots, dir)
		}
	}
	if len(roots) != 1 {
		return nil, "", fmt.Errorf("expected one backup directory for %s, found %d", ns, len(roots))
	}
	i := inventory{}
	hash := sha256.New()
	for _, f := range files {
		path := filepath.Join(roots[0], f.file+".yaml")
		data, ok := b[path]
		if !ok || len(bytes.TrimSpace(data)) == 0 {
			return nil, "", fmt.Errorf("missing or empty %s", path)
		}
		_, _ = fmt.Fprintf(hash, "%s:%d:", f.file, len(data))
		_, _ = hash.Write(data)
		var list unstructured.UnstructuredList
		if err := yaml.Unmarshal(data, &list); err != nil || !strings.HasSuffix(list.GetKind(), "List") {
			return nil, "", fmt.Errorf("invalid Kubernetes list in %s", path)
		}
		for n := range list.Items {
			o := &list.Items[n]
			if o.GetNamespace() != ns || o.GetAPIVersion() != f.api || o.GetKind() != f.kind ||
				len(validation.IsDNS1123Subdomain(o.GetName())) != 0 || i.find(f.kind, o.GetName()) != nil {
				return nil, "", fmt.Errorf("invalid or duplicate object in %s at index %d", path, n)
			}
			i[f.kind] = append(i[f.kind], o)
		}
	}
	if len(i[kindJumpstarter]) != 1 {
		return nil, "", fmt.Errorf("expected one Jumpstarter in %s", ns)
	}
	return i, fmt.Sprintf("%x", hash.Sum(nil)), nil
}
