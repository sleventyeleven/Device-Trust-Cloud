# HTTPS only. There is deliberately no port 80 listener and the security group
# has no port 80 rule, so a plain-HTTP request never reaches anything.
#
# Only /scep/* is forwarded; everything else gets a 404 from the load balancer
# without touching the task, so step-ca's other endpoints are not reachable.

resource "aws_lb" "this" {
  name               = var.name
  load_balancer_type = "application"
  internal           = false
  security_groups    = [aws_security_group.alb.id]
  subnets            = local.subnet_ids

  drop_invalid_header_fields = true
  enable_deletion_protection = var.alb_deletion_protection

  lifecycle {
    precondition {
      condition     = length(distinct([for s in data.aws_subnet.chosen : s.availability_zone])) >= 2
      error_message = "The load balancer needs subnets in at least two availability zones. Set subnet_ids."
    }
  }
}

resource "aws_lb_target_group" "this" {
  name        = var.name
  vpc_id      = data.aws_vpc.selected.id
  target_type = "ip"
  protocol    = "HTTP"
  port        = local.nginx_port

  deregistration_delay = var.alb_deregistration_delay

  health_check {
    # nginx answers this by asking step-ca for the enrollment provisioner's
    # SCEP capabilities, so a healthy target is serving SCEP, not only running.
    path                = "/healthz"
    matcher             = "200"
    interval            = 10
    timeout             = 5
    healthy_threshold   = 2
    unhealthy_threshold = 3
  }
}

resource "aws_lb_listener" "https" {
  count = var.alb_certificate_arn != "" ? 1 : 0

  load_balancer_arn = aws_lb.this.arn
  protocol          = "HTTPS"
  port              = 443
  ssl_policy        = var.alb_tls_policy
  certificate_arn   = var.alb_certificate_arn

  default_action {
    type = "fixed-response"

    fixed_response {
      content_type = "text/plain"
      message_body = "not found\n"
      status_code  = "404"
    }
  }
}

resource "aws_lb_listener_rule" "scep" {
  count = var.alb_certificate_arn != "" ? 1 : 0

  listener_arn = aws_lb_listener.https[0].arn
  priority     = 10

  action {
    type             = "forward"
    target_group_arn = aws_lb_target_group.this.arn
  }

  condition {
    path_pattern {
      values = ["/scep/*"]
    }
  }
}
