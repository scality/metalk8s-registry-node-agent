/*
Copyright 2025 Scality.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package v1alpha1

import (
	"context"
	"fmt"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/hashicorp/go-version"
	metalk8sv1alpha1 "github.com/scality/metalk8s-registry-node-agent/api/v1alpha1"
)

// nolint:unused
// log is for logging in this package.
var nodesolutionarchivelog = logf.Log.WithName("nodesolutionarchive-resource")

// SetupNodeSolutionArchiveWebhookWithManager registers the webhook for NodeSolutionArchive in the manager.
func SetupNodeSolutionArchiveWebhookWithManager(mgr ctrl.Manager) error {
	return ctrl.NewWebhookManagedBy(mgr, &metalk8sv1alpha1.NodeSolutionArchive{}).
		WithValidator(&NodeSolutionArchiveValidator{
			client: mgr.GetClient(),
		}).
		Complete()
}

// NOTE: If you want to customise the 'path', use the flags '--defaulting-path' or '--validation-path'.
// +kubebuilder:webhook:path=/validate-metalk8s-scality-com-v1alpha1-nodesolutionarchive,mutating=false,failurePolicy=fail,sideEffects=None,groups=metalk8s.scality.com,resources=nodesolutionarchives,verbs=create,versions=v1alpha1,name=vnodesolutionarchive-v1alpha1.kb.io,admissionReviewVersions=v1

// NodeSolutionArchiveValidator struct is responsible for validating the NodeSolutionArchive resource
// when it is created, updated, or deleted.
//
// NOTE: The +kubebuilder:object:generate=false marker prevents controller-gen from generating DeepCopy methods,
// as this struct is used only for temporary operations and does not need to be deeply copied.
type NodeSolutionArchiveValidator struct {
	client client.Client
}

var _ admission.Validator[*metalk8sv1alpha1.NodeSolutionArchive] = &NodeSolutionArchiveValidator{}

// NOTE: one Service serves the webhook of all node agents, so this request
// can be for an NSA of any node. Do not check the local host here before
// the routing per node is done (MK8S-582).

// ValidateCreate implements admission.Validator so a webhook will be registered for the type NodeSolutionArchive.
func (v *NodeSolutionArchiveValidator) ValidateCreate(ctx context.Context, obj *metalk8sv1alpha1.NodeSolutionArchive) (admission.Warnings, error) {
	nodesolutionarchivelog.Info("Validation for NodeSolutionArchive upon creation", "name", obj.GetName())

	return nil, validateNodeSolutionArchive(ctx, v.client, obj)
}

// ValidateUpdate implements admission.Validator so a webhook will be registered for the type NodeSolutionArchive.
func (v *NodeSolutionArchiveValidator) ValidateUpdate(_ context.Context, oldObj, newObj *metalk8sv1alpha1.NodeSolutionArchive) (admission.Warnings, error) {
	// Careful: not activated by default
	// To enable it think about changing "verbs=create" to "verbs=create,update" in "+kubebuilder:webhook" annotation above
	return nil, nil
}

// ValidateDelete implements admission.Validator so a webhook will be registered for the type NodeSolutionArchive.
func (v *NodeSolutionArchiveValidator) ValidateDelete(_ context.Context, obj *metalk8sv1alpha1.NodeSolutionArchive) (admission.Warnings, error) {
	// Careful: not activated by default
	// To enable it think about changing "verbs=create" to "verbs=create,delete" in "+kubebuilder:webhook" annotation above
	return nil, nil
}

func validateNodeSolutionArchive(ctx context.Context, c client.Client, nodesolutionarchive *metalk8sv1alpha1.NodeSolutionArchive) error {
	// Validate the version is conform to SemVer convention
	_, err := version.NewVersion(nodesolutionarchive.Spec.Version)
	if err != nil {
		return fmt.Errorf("version is not conform to SemVer convention: %s", nodesolutionarchive.Spec.Version)
	}
	solutionArchiveNameVersion := fmt.Sprintf("%s-%s", nodesolutionarchive.Spec.Name, nodesolutionarchive.Spec.Version)
	naList := &metalk8sv1alpha1.NodeSolutionArchiveList{}
	if err := c.List(ctx, naList, client.MatchingFields{"SolutionArchiveNameVersion": solutionArchiveNameVersion}); err != nil {
		return err
	}
	// Check if any of the found NodeSolutionArchives is for the same node
	for _, item := range naList.Items {
		if item.Spec.NodeName == nodesolutionarchive.Spec.NodeName {
			return fmt.Errorf("solution archive %s already exists for node %s", solutionArchiveNameVersion, nodesolutionarchive.Spec.NodeName)
		}
	}

	return nil
}
