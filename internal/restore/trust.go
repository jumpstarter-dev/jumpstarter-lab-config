package restore

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"reflect"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var signing = []string{"jumpstarter-controller-secret", "jumpstarter-router-secret"}

func (r *run) trustSecret(name string) bool {
	return name == r.name+"-ca" || name == signing[0] || name == signing[1]
}

func pair(s *object) (*x509.Certificate, error) {
	data, _, _ := unstructured.NestedStringMap(s.Object, "data")
	crt, _ := base64.StdEncoding.DecodeString(data["tls.crt"])
	key, _ := base64.StdEncoding.DecodeString(data["tls.key"])
	p, err := tls.X509KeyPair(crt, key)
	if err != nil {
		return nil, fmt.Errorf("invalid TLS pair in Secret/%s", s.GetName())
	}
	return x509.ParseCertificate(p.Certificate[0])
}

func (r *run) validateTrust() error {
	for _, name := range signing {
		s := r.items.find(kindSecret, name)
		if s == nil || value(s, "data", "key") == "" {
			return fmt.Errorf("missing signing Secret/%s", name)
		}
	}
	name := r.name + "-ca"
	s := r.items.find(kindSecret, name)
	if s == nil || r.items.find(kindCertificate, name) == nil || r.items.find(kindIssuer, name+"-issuer") == nil ||
		r.items.find(kindIssuer, r.name+"-selfsigned-issuer") == nil {
		return fmt.Errorf("missing CA resources for %s", r.name)
	}
	ca, err := pair(s)
	if err != nil {
		return err
	}
	cert := r.items.find(kindCertificate, name)
	if value(cert, "spec", "secretName") != name || value(cert, "spec", "issuerRef", "name") != r.name+"-selfsigned-issuer" ||
		value(r.items.find(kindIssuer, name+"-issuer"), "spec", "ca", "secretName") != name {
		return fmt.Errorf("inconsistent CA certificate or issuer references")
	}
	renew, err := time.ParseDuration(value(cert, "spec", "renewBefore"))
	if err != nil {
		return fmt.Errorf("invalid CA renewal window: %w", err)
	}
	if !ca.IsCA || ca.CheckSignatureFrom(ca) != nil || time.Now().Before(ca.NotBefore) || time.Until(ca.NotAfter) <= renew {
		return fmt.Errorf("backup CA invalid or within renewal window")
	}
	return nil
}

func (r *run) checkTarget(ctx context.Context, js *object) error {
	for _, kind := range []string{kindCertificate, kindIssuer} {
		for _, o := range r.items[kind] {
			if o.GetName() != r.name+"-ca" && o.GetName() != r.name+"-ca-issuer" && o.GetName() != r.name+"-selfsigned-issuer" {
				continue
			}
			live, err := r.get(ctx, kind, o.GetName())
			if apierrors.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			if !metav1.IsControlledBy(live, js) || !reflect.DeepEqual(live.Object["spec"], o.Object["spec"]) {
				return fmt.Errorf("incompatible target %s/%s", kind, o.GetName())
			}
		}
	}
	return nil
}

func condition(o *object, typ string) bool {
	cs, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, c := range cs {
		m, _ := c.(map[string]any)
		if m["type"] == typ && m["status"] == "True" {
			return true
		}
	}
	return false
}

func (r *run) deleteExact(ctx context.Context, o *object) error {
	uid, rv := o.GetUID(), o.GetResourceVersion()
	if err := r.c.Delete(ctx, o, client.Preconditions{UID: &uid, ResourceVersion: &rv}); client.IgnoreNotFound(err) != nil {
		return err
	}
	return r.until(ctx, "deletion of "+o.GetName(), func(ctx context.Context) (bool, error) {
		current, err := r.get(ctx, o.GetKind(), o.GetName())
		return apierrors.IsNotFound(err) || current.GetUID() != uid, client.IgnoreNotFound(err)
	})
}

func (r *run) restoreTrust(ctx context.Context) error {
	name := r.name + "-ca"
	var cert *object
	r.log("Checking Certificate/%s and its issuer", name)
	if err := r.until(ctx, "operator CA", func(ctx context.Context) (bool, error) {
		var err error
		cert, err = r.get(ctx, kindCertificate, name)
		return err == nil && condition(cert, "Ready") && !condition(cert, "Issuing"), client.IgnoreNotFound(err)
	}); err != nil {
		return err
	}
	js, err := r.currentTarget(ctx)
	if err != nil {
		return err
	}
	if err := r.checkTarget(ctx, js); err != nil {
		return err
	}
	src := r.items.find(kindSecret, name)
	current, err := r.get(ctx, kindSecret, name)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(current.Object["data"], src.Object["data"]) {
		// cert-manager compares the latest request against the Secret and
		// otherwise reissues over the restored CA using the target's key.
		reqs, err := r.list(ctx, "CertificateRequest")
		if err != nil {
			return err
		}
		for _, req := range reqs {
			if !metav1.IsControlledBy(&req, cert) {
				continue
			}
			if !condition(&req, "Ready") {
				return fmt.Errorf("CA issuance in progress: %s", req.GetName())
			}
			r.log("Removing completed CA CertificateRequest/%s", req.GetName())
			if err := r.deleteExact(ctx, &req); err != nil {
				return err
			}
		}
	}
	for _, n := range append([]string{name}, signing...) {
		if err := r.put(ctx, r.items.find(kindSecret, n), false); err != nil {
			return fmt.Errorf("%s: %w", n, err)
		}
	}
	// The operator may not watch the CA Secret. Request publication even on a retry.
	js, err = r.currentTarget(ctx)
	if err != nil {
		return err
	}
	before := js.DeepCopy()
	if err := unstructured.SetNestedField(js.Object, time.Now().UTC().Format(time.RFC3339Nano),
		"metadata", "annotations", "jumpstarter.dev/restore-reconcile-at"); err != nil {
		return err
	}
	if err := r.c.Patch(ctx, js, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("trigger operator reconciliation after restoring trust: %w", err)
	}
	if err := r.until(ctx, "restored CA issuer", func(ctx context.Context) (bool, error) {
		i, err := r.get(ctx, kindIssuer, name+"-issuer")
		return err == nil && condition(i, "Ready"), client.IgnoreNotFound(err)
	}); err != nil {
		return err
	}
	r.section("Checking server certificates against the restored CA")
	if err := r.leaves(ctx, true); err != nil {
		return err
	}
	return r.verifyTrust(ctx)
}

func (r *run) leaves(ctx context.Context, reissue bool) error {
	ca, _ := pair(r.items.find(kindSecret, r.name+"-ca"))
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	js, err := r.currentTarget(ctx)
	if err != nil {
		return err
	}
	certs, err := r.list(ctx, kindCertificate)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, cert := range certs {
		if !metav1.IsControlledBy(&cert, js) || value(&cert, "spec", "issuerRef", "name") != r.name+"-ca-issuer" {
			continue
		}
		name := value(&cert, "spec", "secretName")
		if name != cert.GetName() || r.trustSecret(name) {
			return fmt.Errorf("unexpected TLS target %s", name)
		}
		seen[name] = true
		dns, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
		valid := func(s *object) bool {
			leaf, err := pair(s)
			if err != nil {
				return false
			}
			if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots}); err != nil {
				return false
			}
			for _, host := range dns {
				if leaf.VerifyHostname(host) != nil {
					return false
				}
			}
			return true
		}
		if reissue {
			s, err := r.get(ctx, kindSecret, name)
			if client.IgnoreNotFound(err) != nil {
				return err
			}
			if err == nil && !valid(s) {
				if s.GetAnnotations()["cert-manager.io/certificate-name"] != name || value(s, "type") != "kubernetes.io/tls" {
					return fmt.Errorf("refusing to replace unmanaged TLS Secret/%s", name)
				}
				r.log("Reissuing Certificate/%s", name)
				if err := r.deleteExact(ctx, s); err != nil {
					return err
				}
			}
		}
		if err := r.until(ctx, "valid chain for "+name, func(ctx context.Context) (bool, error) {
			s, err := r.get(ctx, kindSecret, name)
			if err != nil {
				return false, client.IgnoreNotFound(err)
			}
			c, err := r.get(ctx, kindCertificate, name)
			return err == nil && condition(c, "Ready") && valid(s), err
		}); err != nil {
			return err
		}
		if reissue {
			r.log("Verified Certificate/%s", name)
		}
	}
	if !seen[r.name+"-controller-tls"] {
		return fmt.Errorf("missing managed controller certificate")
	}
	for i := int64(0); i < replicas(js, "routers", 0); i++ {
		if !seen[fmt.Sprintf("%s-router-%d-tls", r.name, i)] {
			return fmt.Errorf("missing router %d certificate", i)
		}
	}
	return nil
}

func (r *run) verifyTrust(ctx context.Context) error {
	if r.Verbose {
		r.log("Verifying signing Secrets, TLS chains and published CA bundle")
	}
	for _, obj := range [][2]string{{kindIssuer, r.name + "-selfsigned-issuer"}, {kindCertificate, r.name + "-ca"}, {kindIssuer, r.name + "-ca-issuer"}} {
		if err := r.until(ctx, obj[1]+" readiness", func(ctx context.Context) (bool, error) {
			current, err := r.get(ctx, obj[0], obj[1])
			return err == nil && condition(current, "Ready") && !condition(current, "Issuing"), client.IgnoreNotFound(err)
		}); err != nil {
			return err
		}
	}
	for _, name := range append([]string{r.name + "-ca"}, signing...) {
		o, err := r.get(ctx, kindSecret, name)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(o.Object["data"], r.items.find(kindSecret, name).Object["data"]) {
			return fmt.Errorf("restored Secret/%s changed", name)
		}
	}
	if err := r.leaves(ctx, false); err != nil {
		return err
	}
	ca, _ := pair(r.items.find(kindSecret, r.name+"-ca"))
	return r.until(ctx, "published CA bundle", func(ctx context.Context) (bool, error) {
		cm, err := r.get(ctx, "ConfigMap", "jumpstarter-service-ca-cert")
		if err != nil {
			return false, client.IgnoreNotFound(err)
		}
		block, _ := pem.Decode([]byte(value(cm, "data", "ca.crt")))
		return block != nil && bytes.Equal(block.Bytes, ca.Raw), nil
	})
}
