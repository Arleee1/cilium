// SPDX-License-Identifier: Apache-2.0
// Copyright Authors of Cilium

package spire

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/spiffe/go-spiffe/v2/spiffeid"
	yamlv3 "go.yaml.in/yaml/v3"
	"k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	crdvalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/kube-openapi/pkg/validation/spec"
	"sigs.k8s.io/yaml"
)

const (
	bootstrapManagedBy = "cilium-operator-spire-bootstrap"
	crdFilename        = "clusterstaticentries.yaml"
	startupInterval    = 500 * time.Millisecond
	startupTimeout     = 60 * time.Second
)

type bootstrapEntry struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec bootstrapEntrySpec `json:"spec"`
}

type bootstrapEntrySpec struct {
	SPIFFEID  string   `json:"spiffeID"`
	ParentID  string   `json:"parentID"`
	Selectors []string `json:"selectors"`
}

func readBootstrapYAML(files fs.FS, filename string, obj any) error {
	data, err := fs.ReadFile(files, filename)
	if err != nil {
		return fmt.Errorf("read SPIRE HA bootstrap %s: %w", filename, err)
	}
	// Kubernetes' strict YAML unmarshaller checks fields, but only reads the
	// first document. Do not silently discard another resource in the file.
	decoder := yamlv3.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(new(yamlv3.Node)); err != nil {
		return fmt.Errorf("decode SPIRE HA bootstrap %s: %w", filename, err)
	}
	if err := decoder.Decode(new(yamlv3.Node)); err != io.EOF {
		return fmt.Errorf("SPIRE HA bootstrap %s must contain a single YAML document", filename)
	}
	if err := yaml.UnmarshalStrict(data, obj); err != nil {
		return fmt.Errorf("decode SPIRE HA bootstrap %s: %w", filename, err)
	}
	return nil
}

func readBootstrapEntry(files fs.FS, role string) (*bootstrapEntry, error) {
	filename := role + ".yaml"
	var entry bootstrapEntry
	if err := readBootstrapYAML(files, filename, &entry); err != nil {
		return nil, err
	}
	if entry.APIVersion != clusterStaticEntryGVR.GroupVersion().String() || entry.Kind != "ClusterStaticEntry" ||
		entry.Metadata.Name != "spire-bootstrap-"+role {
		return nil, fmt.Errorf("%s must define the %s ClusterStaticEntry named spire-bootstrap-%s", filename, clusterStaticEntryGVR.GroupVersion(), role)
	}
	return &entry, nil
}

func loadBootstrapEntries(files fs.FS, domain string) ([]*unstructured.Unstructured, spiffeid.ID, error) {
	agent, err := readBootstrapEntry(files, "agent")
	if err != nil {
		return nil, spiffeid.ID{}, err
	}
	alias, err := spiffeid.FromString(agent.Spec.SPIFFEID)
	if err != nil || alias.TrustDomain().Name() != domain {
		return nil, spiffeid.ID{}, fmt.Errorf("agent.yaml must have a SPIFFE ID in trust domain %q", domain)
	}
	parts := strings.Split(alias.Path(), "/")
	if len(parts) != 5 || parts[1] != "ns" || parts[3] != "sa" ||
		len(validation.IsDNS1123Label(parts[2])) != 0 || len(validation.IsDNS1123Subdomain(parts[4])) != 0 {
		return nil, alias, fmt.Errorf("agent.yaml must define the SPIRE agent namespace/ServiceAccount alias")
	}
	selectors := slices.Clone(agent.Spec.Selectors)
	slices.Sort(selectors)
	if len(selectors) != 3 || selectors[0] != "k8s_psat:agent_ns:"+parts[2] || selectors[1] != "k8s_psat:agent_sa:"+parts[4] ||
		!strings.HasPrefix(selectors[2], "k8s_psat:cluster:") || len(validation.IsDNS1123Label(strings.TrimPrefix(selectors[2], "k8s_psat:cluster:"))) != 0 ||
		agent.Spec.ParentID != "spiffe://"+domain+"/spire/server" {
		return nil, alias, fmt.Errorf("agent.yaml must use the SPIRE server parent and exact cluster, namespace and ServiceAccount PSAT selectors")
	}

	ztunnel, err := readBootstrapEntry(files, "ztunnel")
	if err != nil {
		return nil, alias, err
	}
	selectors = slices.Clone(ztunnel.Spec.Selectors)
	slices.Sort(selectors)
	if ztunnel.Spec.SPIFFEID != "spiffe://"+domain+"/ztunnel" || ztunnel.Spec.ParentID != alias.String() || len(selectors) != 2 ||
		!strings.HasPrefix(selectors[0], "k8s:ns:") || len(validation.IsDNS1123Label(strings.TrimPrefix(selectors[0], "k8s:ns:"))) != 0 ||
		!strings.HasPrefix(selectors[1], "k8s:sa:") || len(validation.IsDNS1123Subdomain(strings.TrimPrefix(selectors[1], "k8s:sa:"))) != 0 {
		return nil, alias, fmt.Errorf("ztunnel.yaml must define the ztunnel identity with the agent alias parent and exact namespace/ServiceAccount selectors")
	}
	objects := make([]*unstructured.Unstructured, 0, 2)
	for _, entry := range []*bootstrapEntry{agent, ztunnel} {
		fields, err := runtime.DefaultUnstructuredConverter.ToUnstructured(entry)
		if err != nil {
			return nil, alias, fmt.Errorf("convert bootstrap %s: %w", entry.Metadata.Name, err)
		}
		object := &unstructured.Unstructured{Object: fields}
		object.SetLabels(map[string]string{crdManagedByLabel: bootstrapManagedBy})
		objects = append(objects, object)
	}
	return objects, alias, nil
}

func loadStaticEntryCRD(files fs.FS) (*apiextensionsv1.CustomResourceDefinition, error) {
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := readBootstrapYAML(files, crdFilename, crd); err != nil {
		return nil, err
	}
	gvr := clusterStaticEntryGVR
	if crd.APIVersion != apiextensionsv1.SchemeGroupVersion.String() || crd.Kind != "CustomResourceDefinition" ||
		crd.Name != gvr.Resource+"."+gvr.Group || crd.Namespace != "" || len(crd.OwnerReferences) != 0 ||
		crd.Spec.Group != gvr.Group || crd.Spec.Names.Plural != gvr.Resource || crd.Spec.Names.Kind != "ClusterStaticEntry" ||
		crd.Spec.Scope != apiextensionsv1.ClusterScoped || len(crd.Spec.Versions) != 1 {
		return nil, fmt.Errorf("%s must define the cluster-scoped ClusterStaticEntry CRD %s.%s", crdFilename, gvr.Resource, gvr.Group)
	}
	v := crd.Spec.Versions[0]
	if v.Name != gvr.Version || !v.Served || !v.Storage || v.Schema == nil || v.Schema.OpenAPIV3Schema == nil ||
		v.Subresources == nil || v.Subresources.Status == nil {
		return nil, fmt.Errorf("%s must define the served/storage version %s with an OpenAPI schema and status subresource", crdFilename, gvr.Version)
	}
	apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(crd)
	return crd, nil
}

// Check the files together before creating a CRD that cannot serve our entries.
func validateBootstrapSchema(crd *apiextensionsv1.CustomResourceDefinition, entries []*unstructured.Unstructured) error {
	var schema apiextensions.CustomResourceValidation
	if err := apiextensionsv1.Convert_v1_CustomResourceValidation_To_apiextensions_CustomResourceValidation(crd.Spec.Versions[0].Schema, &schema, nil); err != nil {
		return fmt.Errorf("convert schema in %s: %w", crdFilename, err)
	}
	var openAPI spec.Schema
	// A CRD schema must be self-contained. The OpenAPI validator assumes
	// references have already been resolved.
	if err := crdvalidation.ConvertJSONSchemaPropsWithPostProcess(schema.OpenAPIV3Schema, &openAPI, func(s *spec.Schema) error {
		if s.Ref.String() != "" {
			return errors.New("schema references are not supported")
		}
		return nil
	}); err != nil {
		return fmt.Errorf("invalid schema in %s: %w", crdFilename, err)
	}
	validator := crdvalidation.NewSchemaValidatorFromOpenAPI(&openAPI)
	for _, entry := range entries {
		// An undeclared spec field can pass validation but be pruned on create.
		for key := range entry.Object["spec"].(map[string]any) {
			if _, ok := openAPI.Properties["spec"].Properties[key]; !ok {
				return fmt.Errorf("%s does not declare spec.%s used by bootstrap %s", crdFilename, key, entry.GetName())
			}
		}
		if err := crdvalidation.ValidateCustomResource(nil, entry.Object, validator).ToAggregate(); err != nil {
			return fmt.Errorf("bootstrap %s does not match %s: %w", entry.GetName(), crdFilename, err)
		}
	}
	return nil
}

func retryableStartup(err error) bool {
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
		apierrors.IsTooManyRequests(err) || apierrors.IsServiceUnavailable(err) ||
		apierrors.IsAlreadyExists(err)
}

func (c *CRDClient) startup(ctx context.Context, operation string, fn func(context.Context) (bool, error)) error {
	var lastErr error
	err := wait.PollUntilContextTimeout(ctx, startupInterval, startupTimeout, true, func(ctx context.Context) (bool, error) {
		ready, err := fn(ctx)
		if retryableStartup(err) {
			lastErr = err
			c.logger.Warn("Retrying SPIRE HA startup", "operation", operation, "error", err)
			return false, nil
		}
		return ready, err
	})
	if err != nil {
		return errors.Join(err, lastErr)
	}
	return nil
}

func (c *CRDClient) ensureCRD(ctx context.Context) error {
	desired := c.desiredCRD
	return c.startup(ctx, "establish CRD", func(ctx context.Context) (bool, error) {
		current, err := c.crds.Get(ctx, desired.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			current, err = c.crds.Create(ctx, desired, metav1.CreateOptions{})
			if err == nil {
				c.logger.Info("Created SPIRE ClusterStaticEntry CRD", "name", desired.Name)
			}
		}
		if err != nil {
			return false, err
		}
		if current.DeletionTimestamp != nil {
			return false, fmt.Errorf("SPIRE CRD %q is being deleted", current.Name)
		}
		// Existing schemas may have another owner. Never upgrade or adopt them
		// implicitly, including when Cilium CRD creation is skipped.
		apiextensionsv1.SetObjectDefaults_CustomResourceDefinition(current)
		if !apiequality.Semantic.DeepEqual(current.Spec, desired.Spec) {
			return false, fmt.Errorf("SPIRE CRD %q differs from the mounted schema; review schema compatibility before starting HA", current.Name)
		}
		established := false
		for _, condition := range current.Status.Conditions {
			if condition.Type == apiextensionsv1.NamesAccepted && condition.Status == apiextensionsv1.ConditionFalse {
				return false, fmt.Errorf("SPIRE CRD names not accepted: %s: %s", condition.Reason, condition.Message)
			}
			if condition.Type == apiextensionsv1.Established && condition.Status == apiextensionsv1.ConditionTrue {
				established = true
			}
		}
		return established, nil
	})
}

func (c *CRDClient) ensureBootstraps(ctx context.Context) error {
	return c.startup(ctx, "ensure bootstrap entries", func(ctx context.Context) (bool, error) {
		var missing []*unstructured.Unstructured
		for _, desired := range c.bootstraps {
			current, err := c.client.Get(ctx, desired.GetName(), metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				missing = append(missing, desired)
				continue
			}
			if err != nil {
				return false, fmt.Errorf("get bootstrap %q: %w", desired.GetName(), err)
			}
			if current.GetDeletionTimestamp() != nil {
				return false, fmt.Errorf("bootstrap %q is being deleted", current.GetName())
			}
			if current.GetLabels()[crdManagedByLabel] != bootstrapManagedBy || len(current.GetOwnerReferences()) != 0 {
				return false, fmt.Errorf("bootstrap %q has conflicting ownership; refusing to adopt it", current.GetName())
			}
			if !apiequality.Semantic.DeepEqual(current.Object["spec"], desired.Object["spec"]) {
				return false, fmt.Errorf("bootstrap %q has an incompatible spec; refusing to overwrite registration intent", current.GetName())
			}
		}
		for _, desired := range missing {
			if _, err := c.client.Create(ctx, desired, metav1.CreateOptions{}); err != nil {
				if apierrors.IsNotFound(err) {
					// Establishment can precede serving the new resource endpoint.
					c.logger.Warn("SPIRE bootstrap API is not yet available", "error", err)
					return false, nil
				}
				return false, fmt.Errorf("create bootstrap %q: %w", desired.GetName(), err)
			}
			c.logger.Info("Created SPIRE bootstrap entry", "name", desired.GetName())
		}
		// Read back creations through the same conflict checks before releasing
		// the workload reconciler, including after an AlreadyExists race.
		return len(missing) == 0, nil
	})
}
