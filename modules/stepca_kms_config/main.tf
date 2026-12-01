# Renders the step-ca configuration for the low-cost design: step-ca is a full
# CA whose intermediate key lives in a cloud KMS (it never holds the key), with
# no database, and two SCEP provisioners whose webhooks are served by the
# device-trust-webhook next to it. Shared by aws-lite and gcp-lite.
#
# The SCEP decrypter certificate and key cannot be known here (they are made
# by the PKI bootstrap and kept outside Terraform state), so the output holds
# two placeholders. Whatever starts step-ca replaces them with the base64 of
# the PEM files before writing the final file.

locals {
  decrypter_cert_placeholder = "@@DTW_DECRYPTER_CERT_B64@@"
  decrypter_key_placeholder  = "@@DTW_DECRYPTER_KEY_B64@@"

  provisioner_names = [var.enroll_provisioner, var.renew_provisioner]

  provisioners = [
    for name in local.provisioner_names : {
      type    = "SCEP"
      name    = name
      forceCN = true
      options = {
        webhooks = [
          {
            name     = "dtw-challenge"
            url      = "${var.webhook_base_url}/scep/challenge"
            kind     = "SCEPCHALLENGE"
            certType = "X509"
          },
          {
            # Writes the issuance ledger. The provisioner name travels in the
            # query because NOTIFYING webhooks do not carry it.
            name     = "dtw-notify"
            url      = "${var.webhook_base_url}/scep/notify?provisioner=${name}"
            kind     = "NOTIFYING"
            certType = "X509"
          },
        ]
      }
      claims = {
        minTLSCertDuration     = "5m"
        maxTLSCertDuration     = var.cert_lifetime
        defaultTLSCertDuration = var.cert_lifetime
      }
      minimumPublicKeyLength        = 2048
      encryptionAlgorithmIdentifier = 2
      decrypterCertificate          = local.decrypter_cert_placeholder
      decrypterKeyPEM               = local.decrypter_key_placeholder
    }
  ]

  ca_json = {
    root     = "${var.config_dir}/root.crt"
    crt      = "${var.config_dir}/intermediate.crt"
    key      = var.intermediate_key_uri
    kms      = { for k, v in var.kms : k => v if v != null }
    address  = ":${var.port}"
    dnsNames = ["localhost", "127.0.0.1"]
    logger   = { format = var.log_format }
    authority = {
      provisioners = local.provisioners
    }
  }
}
