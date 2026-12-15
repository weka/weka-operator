package config

import "testing"

func TestApplyOLMWebhookModeKeepsAdmissionAndOLMEndpoint(t *testing.T) {
	saved := Config
	t.Cleanup(func() { Config = saved })

	Config.Webhook = WebhookConfig{OLMManaged: true, Port: 8443, CertDir: "/custom"}
	Config.AdmissionControl.Enabled = false
	applyOLMWebhookMode()
	if !Config.AdmissionControl.Enabled || Config.Webhook.Port != DefaultWebhookPort || Config.Webhook.CertDir != DefaultWebhookCertDir {
		t.Errorf("OLM mode: enabled=%v port=%d certDir=%s", Config.AdmissionControl.Enabled, Config.Webhook.Port, Config.Webhook.CertDir)
	}

	Config.Webhook = WebhookConfig{Port: 8443, CertDir: "/custom"}
	Config.AdmissionControl.Enabled = false
	applyOLMWebhookMode()
	if Config.AdmissionControl.Enabled || Config.Webhook.Port != 8443 || Config.Webhook.CertDir != "/custom" {
		t.Errorf("non-OLM settings changed: enabled=%v port=%d certDir=%s", Config.AdmissionControl.Enabled, Config.Webhook.Port, Config.Webhook.CertDir)
	}
}
