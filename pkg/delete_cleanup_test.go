// pkg/delete_cleanup_test.go
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	log "github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicclient "k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"
)

var cleanupListKinds = map[schema.GroupVersionResource]string{
	vmwareSourceGVR:       "VmwareSourceList",
	ovaSourceGVR:          "OvaSourceList",
	forkliftProviderGVR:   "ProviderList",
	forkliftPlanGVR:       "PlanList",
	forkliftMigrationGVR:  "MigrationList",
	forkliftNetworkMapGVR: "NetworkMapList",
	forkliftStorageMapGVR: "StorageMapList",
	vmiGVR:                "VirtualMachineImportList",
}

func customResource(gvr schema.GroupVersionResource, namespace, name string, spec map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": gvr.GroupVersion().String(),
		"kind":       strings.TrimSuffix(cleanupListKinds[gvr], "List"),
		"metadata":   map[string]interface{}{"name": name, "namespace": namespace, "uid": namespace + "/" + name},
		"spec":       spec,
	}}
}

// sourceUsing builds a source that uses a Secret; an empty secretNS leaves the namespace out.
func sourceUsing(gvr schema.GroupVersionResource, namespace, name, secretNS, secret string) *unstructured.Unstructured {
	ref := map[string]interface{}{"name": secret}
	if secretNS != "" {
		ref["namespace"] = secretNS
	}
	return customResource(gvr, namespace, name, map[string]interface{}{secretRefField[gvr]: ref})
}

func cleanupClients(secrets []runtime.Object, objects ...runtime.Object) (*K8sClients, *dynamicfake.FakeDynamicClient) {
	dynamic := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), cleanupListKinds, objects...)
	return &K8sClients{Clientset: fake.NewSimpleClientset(secrets...), Dynamic: dynamic}, dynamic
}

func failList(client *dynamicfake.FakeDynamicClient, gvr schema.GroupVersionResource, err error) {
	client.PrependReactor("list", gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, err
	})
}

func resourceExists(t *testing.T, clients *K8sClients, gvr schema.GroupVersionResource, namespace, name string) bool {
	t.Helper()
	_, err := clients.Dynamic.Resource(gvr).Namespace(namespace).Get(context.TODO(), name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// assertSecretDeletedByUID checks that the Secret delete was limited to the given UID.
func assertSecretDeletedByUID(t *testing.T, actions []k8stesting.Action, uid string) {
	t.Helper()
	for _, action := range actions {
		if !action.Matches("delete", "secrets") {
			continue
		}
		p := action.(k8stesting.DeleteActionImpl).DeleteOptions.Preconditions
		if p == nil || p.UID == nil || string(*p.UID) != uid {
			t.Errorf("delete preconditions = %+v, want UID %s", p, uid)
		}
		return
	}
	t.Error("no Secret was deleted")
}

type sourceKind struct {
	gvr    schema.GroupVersionResource
	remove func(*K8sClients) http.HandlerFunc
	suffix string
}

var sourceKinds = []sourceKind{
	{vmwareSourceGVR, DeleteVmwareSourceHandler, "-credentials"},
	{ovaSourceGVR, DeleteOvaSourceHandler, "-ova-credentials"},
	{forkliftProviderGVR, DeleteForkliftProviderHandler, "-secret"},
}

func TestDeleteSource_SecretCleanup(t *testing.T) {
	ours := map[string]string{exportLabelManagedBy: exportManagedByValue}
	notInstalled := apierrors.NewNotFound(schema.GroupResource{}, "")

	for _, kind := range sourceKinds {
		generated := "src" + kind.suffix
		tests := []struct {
			name     string
			secret   string
			secretNS string
			labels   map[string]string
			others   []runtime.Object
			listErr  map[schema.GroupVersionResource]error
			wantKept bool
		}{
			{name: "created by the UI and unused", secret: "any-name", labels: ours},
			{name: "older version, generated name", secret: generated},
			{name: "namespace left out of the reference", secret: generated, secretNS: "omit"},
			{name: "no label, other name", secret: "team-vcenter", wantKept: true},
			{name: "generated name, other manager", secret: generated, labels: map[string]string{exportLabelManagedBy: "Helm"}, wantKept: true},
			{name: "secret in another namespace", secret: generated, secretNS: "other", labels: ours, wantKept: true},
			{
				name: "used by a VmwareSource", secret: generated, labels: ours, wantKept: true,
				others: []runtime.Object{sourceUsing(vmwareSourceGVR, "other", "src", "ns", generated)},
			},
			{
				name: "used by an OvaSource", secret: generated, labels: ours, wantKept: true,
				others: []runtime.Object{sourceUsing(ovaSourceGVR, "other", "src", "ns", generated)},
			},
			{
				name: "used by a Provider that leaves the namespace out", secret: generated, labels: ours, wantKept: true,
				others: []runtime.Object{sourceUsing(forkliftProviderGVR, "ns", "second", "", generated)},
			},
			{
				name: "same secret name in another namespace", secret: generated, labels: ours,
				others: []runtime.Object{sourceUsing(vmwareSourceGVR, "other", "src", "other", generated)},
			},
			{
				name: "VmwareSources cannot be listed", secret: generated, labels: ours, wantKept: true,
				listErr: map[schema.GroupVersionResource]error{vmwareSourceGVR: errors.New("timeout")},
			},
			{
				name: "OvaSources cannot be listed", secret: generated, labels: ours, wantKept: true,
				listErr: map[schema.GroupVersionResource]error{ovaSourceGVR: errors.New("timeout")},
			},
			{
				name: "Providers cannot be listed", secret: generated, labels: ours, wantKept: true,
				listErr: map[schema.GroupVersionResource]error{forkliftProviderGVR: errors.New("timeout")},
			},
			{
				name: "CRDs not installed", secret: generated, labels: ours,
				listErr: map[schema.GroupVersionResource]error{vmwareSourceGVR: notInstalled, ovaSourceGVR: notInstalled, forkliftProviderGVR: notInstalled},
			},
		}
		for _, tt := range tests {
			t.Run(kind.gvr.Resource+"/"+tt.name, func(t *testing.T) {
				refNS, actualNS := "ns", "ns"
				switch tt.secretNS {
				case "omit":
					refNS = ""
				case "other":
					refNS, actualNS = "other", "other"
				}
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tt.secret, Namespace: actualNS, Labels: tt.labels, UID: "secret-uid"}}
				objects := append([]runtime.Object{sourceUsing(kind.gvr, "ns", "src", refNS, tt.secret)}, tt.others...)
				clients, dynamic := cleanupClients([]runtime.Object{secret}, objects...)
				for gvr, err := range tt.listErr {
					failList(dynamic, gvr, err)
				}

				rr := executeRequest(kind.remove(clients), "DELETE", "/", nil, map[string]string{"namespace": "ns", "name": "src"})
				if rr.Code != http.StatusNoContent {
					t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
				}
				if resourceExists(t, clients, kind.gvr, "ns", "src") {
					t.Error("the source was not deleted")
				}
				_, err := clients.Clientset.CoreV1().Secrets(actualNS).Get(context.TODO(), tt.secret, metav1.GetOptions{})
				if err != nil && !apierrors.IsNotFound(err) {
					t.Fatal(err)
				}
				if kept := err == nil; kept != tt.wantKept {
					t.Errorf("secret kept = %v, want %v", kept, tt.wantKept)
				}
				if !tt.wantKept {
					assertSecretDeletedByUID(t, clients.Clientset.(*fake.Clientset).Actions(), "secret-uid")
				}
			})
		}
	}
}

// A finalizer keeps the deleted source listed; it must not count as a user of its own Secret.
func TestDeleteSource_StillListedByFinalizer(t *testing.T) {
	source := sourceUsing(vmwareSourceGVR, "ns", "src", "ns", "src-credentials")
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "src-credentials", Namespace: "ns"}}
	clients, dynamic := cleanupClients([]runtime.Object{secret}, source)
	dynamic.PrependReactor("delete", vmwareSourceGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, nil
	})

	executeRequest(DeleteVmwareSourceHandler(clients), "DELETE", "/", nil, map[string]string{"namespace": "ns", "name": "src"})

	if _, err := clients.Clientset.CoreV1().Secrets("ns").Get(context.TODO(), "src-credentials", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("secret should be gone, got err = %v", err)
	}
}

func TestCreateSource_LabelsSecret(t *testing.T) {
	creators := map[string]func(*K8sClients) http.HandlerFunc{
		"src-credentials":     CreateVmwareSourceHandler,
		"src-ova-credentials": CreateOvaSourceHandler,
		"src-secret":          CreateForkliftProviderHandler,
	}
	for secretName, create := range creators {
		t.Run(secretName, func(t *testing.T) {
			clients, _ := cleanupClients(nil)
			rr := executeRequest(create(clients), "POST", "/", map[string]string{"name": "src", "namespace": "ns"}, nil)
			if rr.Code != http.StatusCreated {
				t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
			}
			secret, err := clients.Clientset.CoreV1().Secrets("ns").Get(context.TODO(), secretName, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if got := secret.Labels[exportLabelManagedBy]; got != exportManagedByValue {
				t.Errorf("managed-by label = %q", got)
			}
		})
	}
}

// migration builds a Migration of Plan ns/plan; an empty condition means it never started.
func migration(namespace, name, planNS, plan, condition, status string) *unstructured.Unstructured {
	m := customResource(forkliftMigrationGVR, namespace, name, map[string]interface{}{
		"plan": map[string]interface{}{"name": plan, "namespace": planNS},
	})
	if condition != "" {
		m.Object["status"] = map[string]interface{}{"conditions": []interface{}{
			map[string]interface{}{"type": condition, "status": status},
		}}
	}
	return m
}

func planWithMaps() []runtime.Object {
	return []runtime.Object{
		customResource(forkliftPlanGVR, "ns", "p", map[string]interface{}{"map": map[string]interface{}{
			"network": map[string]interface{}{"name": "p-network-map"},
			"storage": map[string]interface{}{"name": "p-storage-map"},
		}}),
		customResource(forkliftNetworkMapGVR, "ns", "p-network-map", nil),
		customResource(forkliftStorageMapGVR, "ns", "p-storage-map", nil),
	}
}

func assertPlanObjects(t *testing.T, clients *K8sClients, want bool) {
	t.Helper()
	for gvr, name := range map[schema.GroupVersionResource]string{
		forkliftPlanGVR: "p", forkliftNetworkMapGVR: "p-network-map", forkliftStorageMapGVR: "p-storage-map",
	} {
		if got := resourceExists(t, clients, gvr, "ns", name); got != want {
			t.Errorf("%s exists = %v, want %v", gvr.Resource, got, want)
		}
	}
}

func deletePlan(clients *K8sClients) (int, string) {
	rr := executeRequest(DeleteForkliftPlanHandler(clients), "DELETE", "/", nil, map[string]string{"namespace": "ns", "name": "p"})
	var body map[string]string
	_ = json.Unmarshal(rr.Body.Bytes(), &body)
	return rr.Code, body["error"]
}

func TestDeleteForkliftPlan_RemovesFinishedMigrations(t *testing.T) {
	clients, _ := cleanupClients(nil, append(planWithMaps(),
		migration("ns", "p-migration", "ns", "p", "Succeeded", "True"),
		migration("ns", "p-manual", "", "p", "Failed", "True"),
		migration("other", "p-remote", "ns", "p", "Canceled", "True"),
		migration("ns", "q-migration", "ns", "q", "Running", "True"),
		migration("other", "p-migration", "other", "p", "Running", "True"),
	)...)

	if code, msg := deletePlan(clients); code != http.StatusNoContent {
		t.Fatalf("status = %d, error %q", code, msg)
	}
	assertPlanObjects(t, clients, false)
	for _, m := range []struct {
		namespace, name string
		want            bool
	}{
		{"ns", "p-migration", false},
		{"ns", "p-manual", false},
		{"other", "p-remote", false},
		{"ns", "q-migration", true},
		{"other", "p-migration", true},
	} {
		if got := resourceExists(t, clients, forkliftMigrationGVR, m.namespace, m.name); got != m.want {
			t.Errorf("migration %s/%s exists = %v, want %v", m.namespace, m.name, got, m.want)
		}
	}
}

func TestDeleteForkliftPlan_WithoutMigrations(t *testing.T) {
	clients, _ := cleanupClients(nil, planWithMaps()...)
	if code, msg := deletePlan(clients); code != http.StatusNoContent {
		t.Fatalf("status = %d, error %q", code, msg)
	}
	assertPlanObjects(t, clients, false)
}

func TestDeleteForkliftPlan_RefusesUnfinishedMigration(t *testing.T) {
	for name, unfinished := range map[string]*unstructured.Unstructured{
		"running":             migration("ns", "p-now", "ns", "p", "Running", "True"),
		"not started":         migration("ns", "p-now", "ns", "p", "", ""),
		"result not yet true": migration("ns", "p-now", "ns", "p", "Succeeded", "False"),
	} {
		t.Run(name, func(t *testing.T) {
			clients, _ := cleanupClients(nil, append(planWithMaps(),
				migration("ns", "p-before", "ns", "p", "Failed", "True"), unfinished)...)

			code, msg := deletePlan(clients)
			if code != http.StatusConflict || !strings.Contains(msg, "ns/p-now") {
				t.Errorf("status = %d, error %q", code, msg)
			}
			assertPlanObjects(t, clients, true)
			for _, m := range []string{"p-before", "p-now"} {
				if !resourceExists(t, clients, forkliftMigrationGVR, "ns", m) {
					t.Errorf("migration %s was deleted", m)
				}
			}
		})
	}
}

func TestDeleteForkliftPlan_KeepsEverythingWhenMigrationsCannotBeListed(t *testing.T) {
	clients, dynamic := cleanupClients(nil, append(planWithMaps(),
		migration("ns", "p-migration", "ns", "p", "Succeeded", "True"))...)
	failList(dynamic, forkliftMigrationGVR, errors.New("timeout"))

	if code, _ := deletePlan(clients); code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", code)
	}
	assertPlanObjects(t, clients, true)
	if !resourceExists(t, clients, forkliftMigrationGVR, "ns", "p-migration") {
		t.Error("the migration was deleted")
	}
}

func TestDeleteForkliftPlan_CleanupErrors(t *testing.T) {
	for _, dependent := range []struct {
		gvr     schema.GroupVersionResource
		warning string
	}{
		{forkliftMigrationGVR, "Failed to delete Migration"},
		{forkliftNetworkMapGVR, "Failed to delete associated NetworkMap"},
		{forkliftStorageMapGVR, "Failed to delete associated StorageMap"},
	} {
		for name, tt := range map[string]struct {
			err      error
			wantWarn bool
		}{
			"refused":      {errors.New("admission webhook denied the request"), true},
			"already gone": {apierrors.NewNotFound(schema.GroupResource{}, "p"), false},
		} {
			t.Run(dependent.gvr.Resource+"/"+name, func(t *testing.T) {
				clients, dynamic := cleanupClients(nil, append(planWithMaps(),
					migration("ns", "p-migration", "ns", "p", "Succeeded", "True"))...)
				dynamic.PrependReactor("delete", dependent.gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, tt.err
				})
				var logged bytes.Buffer
				log.SetOutput(&logged)
				defer log.SetOutput(os.Stderr)

				if code, msg := deletePlan(clients); code != http.StatusNoContent {
					t.Fatalf("status = %d, error %q", code, msg)
				}
				for gvr, object := range map[schema.GroupVersionResource]string{
					forkliftPlanGVR: "p", forkliftMigrationGVR: "p-migration",
					forkliftNetworkMapGVR: "p-network-map", forkliftStorageMapGVR: "p-storage-map",
				} {
					if gvr != dependent.gvr && resourceExists(t, clients, gvr, "ns", object) {
						t.Errorf("%s was not deleted", gvr.Resource)
					}
				}
				if warned := strings.Contains(logged.String(), dependent.warning); warned != tt.wantWarn {
					t.Errorf("warning logged = %v, want %v: %s", warned, tt.wantWarn, logged.String())
				}
			})
		}
	}
}

func TestDelete_NotFoundIs404(t *testing.T) {
	handlers := map[schema.GroupVersionResource]func(*K8sClients) http.HandlerFunc{
		vmiGVR:              DeletePlanHandler,
		vmwareSourceGVR:     DeleteVmwareSourceHandler,
		ovaSourceGVR:        DeleteOvaSourceHandler,
		forkliftProviderGVR: DeleteForkliftProviderHandler,
		forkliftPlanGVR:     DeleteForkliftPlanHandler,
	}
	notFound := apierrors.NewNotFound(schema.GroupResource{}, "gone")
	for gvr, handler := range handlers {
		for _, tt := range []struct {
			name, verb string
			err        error
			want       int
		}{
			{"already gone", "", nil, http.StatusNotFound},
			{"gone before the delete", "delete", notFound, http.StatusNotFound},
			{"other delete error", "delete", errors.New("timeout"), http.StatusInternalServerError},
		} {
			t.Run(gvr.Resource+"/"+tt.name, func(t *testing.T) {
				clients, dynamic := cleanupClients(nil)
				if tt.verb != "" {
					clients, dynamic = cleanupClients(nil, customResource(gvr, "ns", "gone", nil))
					dynamic.PrependReactor(tt.verb, gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
						return true, nil, tt.err
					})
				}
				rr := executeRequest(handler(clients), "DELETE", "/", nil, map[string]string{"namespace": "ns", "name": "gone"})
				if rr.Code != tt.want {
					t.Errorf("status = %d, want %d, body %s", rr.Code, tt.want, rr.Body)
				}
			})
		}
	}
}

// stubAPI is a small Kubernetes API that enforces UID preconditions. The fake dynamic client
// drops DeleteOptions, so tests of those use the real clients against this.
type stubAPI struct {
	objects  map[string]map[string]interface{} // by "resource/namespace/name"
	deleted  map[string]string                 // UID precondition of each accepted delete
	afterGet func(key string)
}

func stubKey(resource, namespace, name string) string {
	return resource + "/" + namespace + "/" + name
}

func newStubAPI(t *testing.T, objects map[string]map[string]interface{}) (*stubAPI, *K8sClients) {
	t.Helper()
	api := &stubAPI{objects: objects, deleted: map[string]string{}}
	server := httptest.NewServer(api)
	t.Cleanup(server.Close)
	config := &rest.Config{Host: server.URL}
	dynamic, err := dynamicclient.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	return api, &K8sClients{Clientset: clientset, Dynamic: dynamic}
}

func (s *stubAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, body interface{}) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	resourcePath, key, single := strings.Cut(r.URL.Path, "/namespaces/")
	if !single {
		resource := resourcePath[strings.LastIndex(resourcePath, "/")+1:]
		items := []interface{}{}
		for k, object := range s.objects {
			if strings.HasPrefix(k, resource+"/") {
				items = append(items, object)
			}
		}
		reply(http.StatusOK, map[string]interface{}{"apiVersion": "v1", "kind": "List", "items": items})
		return
	}
	parts := strings.Split(key, "/") // namespace, resource, name
	key = stubKey(parts[1], parts[0], parts[2])
	object, found := s.objects[key]
	if !found {
		reply(http.StatusNotFound, apierrors.NewNotFound(schema.GroupResource{Resource: parts[1]}, parts[2]).Status())
		return
	}
	if r.Method == http.MethodGet {
		reply(http.StatusOK, object)
		if s.afterGet != nil {
			s.afterGet(key)
		}
		return
	}
	var options metav1.DeleteOptions
	_ = json.NewDecoder(r.Body).Decode(&options)
	uid := ""
	if p := options.Preconditions; p != nil && p.UID != nil {
		uid = string(*p.UID)
		if uid != object["metadata"].(map[string]interface{})["uid"] {
			reply(http.StatusConflict, apierrors.NewConflict(schema.GroupResource{Resource: parts[1]}, parts[2], errors.New("Precondition failed")).Status())
			return
		}
	}
	delete(s.objects, key)
	s.deleted[key] = uid
	reply(http.StatusOK, metav1.Status{Status: metav1.StatusSuccess})
}

type deleteCase struct {
	handler func(*K8sClients) http.HandlerFunc
	target  string
	objects map[string]map[string]interface{}
}

// deleteCases holds, for each kind with dependents, the object itself and everything deleted with it.
func deleteCases() map[string]deleteCase {
	cases := map[string]deleteCase{}
	for _, kind := range sourceKinds {
		secret := "p" + kind.suffix
		target := stubKey(kind.gvr.Resource, "ns", "p")
		cases[kind.gvr.Resource] = deleteCase{kind.remove, target, map[string]map[string]interface{}{
			target: sourceUsing(kind.gvr, "ns", "p", "ns", secret).Object,
			stubKey("secrets", "ns", secret): {"apiVersion": "v1", "kind": "Secret", "metadata": map[string]interface{}{
				"name": secret, "namespace": "ns", "uid": "secret-uid",
			}},
		}}
	}
	plan := deleteCase{DeleteForkliftPlanHandler, stubKey("plans", "ns", "p"), map[string]map[string]interface{}{
		stubKey("migrations", "ns", "p-migration"): migration("ns", "p-migration", "ns", "p", "Succeeded", "True").Object,
	}}
	for i, resource := range []string{"plans", "networkmaps", "storagemaps"} {
		object := planWithMaps()[i].(*unstructured.Unstructured)
		plan.objects[stubKey(resource, "ns", object.GetName())] = object.Object
	}
	cases["plans"] = plan
	return cases
}

func TestDelete_LimitedToCheckedUID(t *testing.T) {
	for name, tt := range deleteCases() {
		t.Run(name, func(t *testing.T) {
			want := map[string]string{}
			for key, object := range tt.objects {
				want[key] = object["metadata"].(map[string]interface{})["uid"].(string)
				if strings.HasPrefix(key, "networkmaps/") || strings.HasPrefix(key, "storagemaps/") {
					want[key] = "" // maps are deleted by name
				}
			}
			api, clients := newStubAPI(t, tt.objects)

			rr := executeRequest(tt.handler(clients), "DELETE", "/", nil, map[string]string{"namespace": "ns", "name": "p"})
			if rr.Code != http.StatusNoContent {
				t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
			}
			if !reflect.DeepEqual(api.deleted, want) {
				t.Errorf("deleted = %v, want %v", api.deleted, want)
			}
		})
	}
}

func TestDelete_ReplacedObjectIsKept(t *testing.T) {
	for name, tt := range deleteCases() {
		t.Run(name, func(t *testing.T) {
			api, clients := newStubAPI(t, tt.objects)
			api.afterGet = func(key string) {
				if key == tt.target {
					api.objects[key]["metadata"].(map[string]interface{})["uid"] = "replacement"
				}
			}

			rr := executeRequest(tt.handler(clients), "DELETE", "/", nil, map[string]string{"namespace": "ns", "name": "p"})
			if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "replaced by a new one") {
				t.Errorf("status = %d, body %s", rr.Code, rr.Body)
			}
			if len(api.deleted) != 0 {
				t.Errorf("deleted %v, want nothing", api.deleted)
			}
		})
	}
}

// A source created with the same name right after the delete can use the same Secret.
func TestDeleteSource_KeepsSecretOfReplacement(t *testing.T) {
	for _, kind := range sourceKinds {
		t.Run(kind.gvr.Resource, func(t *testing.T) {
			secretName := "src" + kind.suffix
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: "ns"}}
			clients, dynamic := cleanupClients([]runtime.Object{secret}, sourceUsing(kind.gvr, "ns", "src", "ns", secretName))
			replacement := sourceUsing(kind.gvr, "ns", "src", "ns", secretName)
			replacement.SetUID("replacement")
			dynamic.PrependReactor("delete", kind.gvr.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, dynamic.Tracker().Update(kind.gvr, replacement, "ns")
			})

			rr := executeRequest(kind.remove(clients), "DELETE", "/", nil, map[string]string{"namespace": "ns", "name": "src"})
			if rr.Code != http.StatusNoContent {
				t.Fatalf("status = %d, body %s", rr.Code, rr.Body)
			}
			if _, err := clients.Clientset.CoreV1().Secrets("ns").Get(context.TODO(), secretName, metav1.GetOptions{}); err != nil {
				t.Errorf("the replacement's secret was not kept: %v", err)
			}
		})
	}
}
