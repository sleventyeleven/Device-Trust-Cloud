output "ca_json" {
  description = "ca.json with two placeholders (see decrypter_*_placeholder) to replace before use. Contains no secrets"
  value       = jsonencode(local.ca_json)
}

output "decrypter_cert_placeholder" {
  description = "Text in ca_json to replace with the base64 of the SCEP decrypter certificate PEM"
  value       = local.decrypter_cert_placeholder
}

output "decrypter_key_placeholder" {
  description = "Text in ca_json to replace with the base64 of the SCEP decrypter private key PEM"
  value       = local.decrypter_key_placeholder
}

output "provisioner_names" {
  value = local.provisioner_names
}
