package admission

import (
	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/weka/weka-operator/internal/config"
)

// OLM fixes the Service it creates for a webhookdefinition: it serves
// containerPort and forwards to targetPort of the named deployment's pods.
const (
	olmDeploymentName = "weka-operator-controller-manager"
	olmContainerPort  = 443
)

// WebhookDefinition is one entry of the CSV spec.webhookdefinitions.
type WebhookDefinition struct {
	Type                    string                                       `json:"type"`
	GenerateName            string                                       `json:"generateName"`
	DeploymentName          string                                       `json:"deploymentName"`
	ContainerPort           int32                                        `json:"containerPort"`
	TargetPort              int32                                        `json:"targetPort"`
	WebhookPath             string                                       `json:"webhookPath"`
	Rules                   []admissionregistrationv1.RuleWithOperations `json:"rules"`
	ObjectSelector          *metav1.LabelSelector                        `json:"objectSelector,omitempty"`
	FailurePolicy           admissionregistrationv1.FailurePolicyType    `json:"failurePolicy"`
	SideEffects             admissionregistrationv1.SideEffectClass      `json:"sideEffects"`
	AdmissionReviewVersions []string                                     `json:"admissionReviewVersions"`
	TimeoutSeconds          int32                                        `json:"timeoutSeconds"`
}

// OLMWebhookDefinitions converts the webhooks of the self-managed VWC into CSV
// webhookdefinitions, so both install paths register the same webhooks.
func OLMWebhookDefinitions() []WebhookDefinition {
	m := NewWebhookManager(nil, config.WebhookConfig{}, "", logr.Discard())
	webhooks := m.buildVWC(nil).Webhooks
	defs := make([]WebhookDefinition, 0, len(webhooks))
	for i := range webhooks {
		w := &webhooks[i]
		defs = append(defs, WebhookDefinition{
			Type:                    "ValidatingAdmissionWebhook",
			GenerateName:            w.Name,
			DeploymentName:          olmDeploymentName,
			ContainerPort:           olmContainerPort,
			TargetPort:              config.DefaultWebhookPort,
			WebhookPath:             *w.ClientConfig.Service.Path,
			Rules:                   w.Rules,
			ObjectSelector:          w.ObjectSelector,
			FailurePolicy:           *w.FailurePolicy,
			SideEffects:             *w.SideEffects,
			AdmissionReviewVersions: w.AdmissionReviewVersions,
			TimeoutSeconds:          *w.TimeoutSeconds,
		})
	}
	return defs
}
