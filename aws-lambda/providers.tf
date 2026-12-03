provider "aws" {
  region = var.region

  # Optional: use a named CLI profile instead of the default credential chain.
  profile = var.aws_profile != "" ? var.aws_profile : null

  default_tags {
    tags = var.tags
  }
}
