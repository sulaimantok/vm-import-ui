// pkg/delete_cleanup.go
package main

import (
	"context"
	"fmt"

	log "github.com/sirupsen/logrus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

// secretRefField is the spec field that holds the credentials reference of each source kind.
var secretRefField = map[schema.GroupVersionResource]string{
	vmwareSourceGVR:     "credentials",
	ovaSourceGVR:        "credentials",
	forkliftProviderGVR: "secret",
}

// secretRef returns the Secret a source uses. The namespace defaults to the source's own.
func secretRef(gvr schema.GroupVersionResource, source *unstructured.Unstructured) types.NamespacedName {
	name, _, _ := unstructured.NestedString(source.Object, "spec", secretRefField[gvr], "name")
	namespace, _, _ := unstructured.NestedString(source.Object, "spec", secretRefField[gvr], "namespace")
	if namespace == "" {
		namespace = source.GetNamespace()
	}
	return types.NamespacedName{Namespace: namespace, Name: name}
}

// deleteExactly limits a delete to the object that was checked, not a later one with its name.
func deleteExactly(uid types.UID) metav1.DeleteOptions {
	return metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
}

// deleteSourceSecret removes a deleted source's Secret if this UI created it and nothing else uses it.
// Secrets from versions that set no label are recognised by legacyName, the name the UI generates.
func deleteSourceSecret(clients *K8sClients, gvr schema.GroupVersionResource, source *unstructured.Unstructured, legacyName string) {
	ref := secretRef(gvr, source)
	if ref.Name == "" {
		return
	}
	if ref.Namespace != source.GetNamespace() {
		log.Infof("Keeping secret %s: it is outside the namespace of the deleted source", ref)
		return
	}

	secret, err := clients.Clientset.CoreV1().Secrets(ref.Namespace).Get(context.TODO(), ref.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return
	}
	if err != nil {
		log.Warnf("Keeping secret %s: failed to read it: %v", ref, err)
		return
	}
	manager, labelled := secret.Labels[exportLabelManagedBy]
	if manager != exportManagedByValue && (labelled || ref.Name != legacyName) {
		log.Infof("Keeping secret %s: it was not created by this UI", ref)
		return
	}

	user, err := otherSecretUser(clients, ref, gvr, source)
	if err != nil {
		log.Warnf("Keeping secret %s: failed to check whether it is still used: %v", ref, err)
		return
	}
	if user != "" {
		log.Infof("Keeping secret %s: still used by %s", ref, user)
		return
	}

	if err := clients.Clientset.CoreV1().Secrets(ref.Namespace).Delete(context.TODO(), ref.Name, deleteExactly(secret.UID)); err != nil {
		log.Warnf("Failed to delete secret %s: %v", ref, err)
	}
}

// otherSecretUser names a source other than the deleted one that uses the Secret, or
// returns "". The deleted source is skipped by UID, because a finalizer can keep it listed
// and a new source may already have its name. A source created after the list is not seen.
func otherSecretUser(clients *K8sClients, ref types.NamespacedName, deletedGVR schema.GroupVersionResource, deleted *unstructured.Unstructured) (string, error) {
	for gvr := range secretRefField {
		list, err := clients.Dynamic.Resource(gvr).List(context.TODO(), metav1.ListOptions{})
		if apierrors.IsNotFound(err) {
			continue // the CRD is not installed
		}
		if err != nil {
			return "", fmt.Errorf("list %s: %w", gvr.Resource, err)
		}
		for i := range list.Items {
			item := &list.Items[i]
			if gvr == deletedGVR && item.GetUID() == deleted.GetUID() {
				continue
			}
			if secretRef(gvr, item) == ref {
				return fmt.Sprintf("%s %s/%s", gvr.Resource, item.GetNamespace(), item.GetName()), nil
			}
		}
	}
	return "", nil
}

// migrationsForPlan returns the Migrations, in any namespace, that reference the Plan.
// A Migration created after the list is not seen.
func migrationsForPlan(clients *K8sClients, namespace, name string) ([]unstructured.Unstructured, error) {
	list, err := clients.Dynamic.Resource(forkliftMigrationGVR).List(context.TODO(), metav1.ListOptions{})
	if err != nil {
		return nil, err
	}
	var found []unstructured.Unstructured
	for _, m := range list.Items {
		planName, _, _ := unstructured.NestedString(m.Object, "spec", "plan", "name")
		planNamespace, _, _ := unstructured.NestedString(m.Object, "spec", "plan", "namespace")
		if planNamespace == "" {
			planNamespace = m.GetNamespace()
		}
		if planName == name && planNamespace == namespace {
			found = append(found, m)
		}
	}
	return found, nil
}

// migrationFinished reports whether Forklift has recorded a final result for the Migration.
func migrationFinished(m unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(m.Object, "status", "conditions")
	for _, c := range conditions {
		condition, ok := c.(map[string]interface{})
		if !ok || condition["status"] != "True" {
			continue
		}
		switch condition["type"] {
		case "Succeeded", "Failed", "Canceled":
			return true
		}
	}
	return false
}
