// Command olm-webhookdefs prints the CSV spec.webhookdefinitions as JSON.
package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/weka/weka-operator/internal/admission"
)

func main() {
	if err := json.NewEncoder(os.Stdout).Encode(admission.OLMWebhookDefinitions()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
