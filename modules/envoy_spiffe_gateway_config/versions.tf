# Provider-agnostic: this module renders configuration from inputs and declares
# no resources, so it requires no providers. Keeping required_version only lets
# it be consumed from any root module (root PKI, gcp-lite, aws-lite, ...)
# regardless of which cloud providers that root configures.
terraform {
  required_version = ">= 1.0"
}
