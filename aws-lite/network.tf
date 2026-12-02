# Two security groups and nothing else open:
#   internet --443--> ALB --8080--> task
# The task accepts traffic only from the ALB's group, and can only reach out
# on 443 (AWS APIs: KMS, DynamoDB, Secrets Manager, ECR, logs), to anywhere unless
# task_egress_cidrs narrows it: see that variable for why the default is wide.

resource "aws_security_group" "alb" {
  name        = "${var.name}-alb"
  description = "Load balancer for the ${var.name} SCEP endpoint: HTTPS only"
  vpc_id      = data.aws_vpc.selected.id
}

resource "aws_security_group" "task" {
  name        = "${var.name}-task"
  description = "step-ca, webhook and nginx task: reachable only from the load balancer"
  vpc_id      = data.aws_vpc.selected.id
}

resource "aws_vpc_security_group_ingress_rule" "alb_https" {
  for_each = toset(var.ingress_cidrs)

  security_group_id = aws_security_group.alb.id
  description       = "HTTPS from devices"
  ip_protocol       = "tcp"
  from_port         = 443
  to_port           = 443
  cidr_ipv4         = each.value
}

resource "aws_vpc_security_group_egress_rule" "alb_to_task" {
  security_group_id            = aws_security_group.alb.id
  description                  = "Forward to the task"
  ip_protocol                  = "tcp"
  from_port                    = local.nginx_port
  to_port                      = local.nginx_port
  referenced_security_group_id = aws_security_group.task.id
}

resource "aws_vpc_security_group_ingress_rule" "task_from_alb" {
  security_group_id            = aws_security_group.task.id
  description                  = "nginx, from the load balancer only"
  ip_protocol                  = "tcp"
  from_port                    = local.nginx_port
  to_port                      = local.nginx_port
  referenced_security_group_id = aws_security_group.alb.id
}

resource "aws_vpc_security_group_egress_rule" "task_to_aws" {
  for_each = toset(var.task_egress_cidrs)

  security_group_id = aws_security_group.task.id
  description       = "AWS service APIs over HTTPS"
  ip_protocol       = "tcp"
  from_port         = 443
  to_port           = 443
  cidr_ipv4         = each.value
}

# The rule used to be a single resource. Keep it, instead of recreating it
# (which would cut the task's access to AWS for a moment).
moved {
  from = aws_vpc_security_group_egress_rule.task_to_aws
  to   = aws_vpc_security_group_egress_rule.task_to_aws["0.0.0.0/0"]
}
