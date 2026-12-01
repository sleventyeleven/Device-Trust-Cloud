# One repository, one tag per component (stepca, nginx, webhook). Filled by
# scripts/push-images.sh. Mirroring the upstream step-ca image here, instead of
# letting Fargate pull from Docker Hub, avoids Docker Hub's pull limits and
# keeps the pull inside the region (about 5 s).

resource "aws_ecr_repository" "this" {
  name                 = var.name
  image_tag_mutability = "MUTABLE"
  force_delete         = true

  image_scanning_configuration {
    scan_on_push = true
  }
}

resource "aws_ecr_lifecycle_policy" "this" {
  repository = aws_ecr_repository.this.name

  policy = jsonencode({
    rules = [{
      rulePriority = 1
      description  = "Expire untagged images (superseded tags) after 7 days"
      selection = {
        tagStatus   = "untagged"
        countType   = "sinceImagePushed"
        countUnit   = "days"
        countNumber = 7
      }
      action = { type = "expire" }
    }]
  })
}
