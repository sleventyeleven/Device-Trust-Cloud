# One repository, one family of tags per component: stepca-*, nginx-*, webhook-*.
# Filled by scripts/push-images.sh, which mirrors the upstream step-ca image
# here (instead of letting Fargate pull from Docker Hub: no Docker Hub pull
# limits, and the pull stays inside the region, about 5 s).
#
# The tags are immutable by default (ecr_tag_mutability) and the task does not
# use them: push-images.sh pushes a content-derived tag per image (so a tag
# always names the same bytes) and writes the images' digests to
# images.auto.tfvars, which is what the task definition pulls. A retag cannot
# change what a restarted task runs.

resource "aws_ecr_repository" "this" {
  name                 = var.name
  image_tag_mutability = var.ecr_tag_mutability
  force_delete         = true

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_lifecycle_policy" "this" {
  repository = aws_ecr_repository.this.name

  policy = jsonencode({
    rules = concat(
      [{
        rulePriority = 1
        description  = "Expire untagged images (superseded tags) after 7 days"
        selection = {
          tagStatus   = "untagged"
          countType   = "sinceImagePushed"
          countUnit   = "days"
          countNumber = 7
        }
        action = { type = "expire" }
      }],
      # Immutable tags are never reused, so old images stay until something
      # removes them: keep the newest few of each component.
      [for i, prefix in ["stepca-", "nginx-", "webhook-"] : {
        rulePriority = 2 + i
        description  = "Keep the newest ${var.ecr_keep_images} ${trimsuffix(prefix, "-")} images"
        selection = {
          tagStatus     = "tagged"
          tagPrefixList = [prefix]
          countType     = "imageCountMoreThan"
          countNumber   = var.ecr_keep_images
        }
        action = { type = "expire" }
      }]
    )
  })
}
