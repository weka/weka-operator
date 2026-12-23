// Package clustersecret names the keys of the WEKA cluster Secret, which the operator writes and
// weka-cosi reads, and the class parameters that select one.
package clustersecret

const (
	Username           = "username"
	Password           = "password"
	Organization       = "organization"
	Endpoints          = "endpoints"
	Scheme             = "scheme"
	CACertificate      = "caCertificate"
	S3Endpoint         = "s3Endpoint"
	AllowInsecureHttps = "allowInsecureHttps"
)

// Class parameters that select a cluster Secret instead of the driver's default one.
const (
	ParamSecretName      = "secretName"
	ParamSecretNamespace = "secretNamespace"
)
