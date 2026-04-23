output "alb_dns_name" {
  description = "Public DNS name of the ALB. Alias a Route53 record at this."
  value       = aws_lb.api.dns_name
}

output "alb_zone_id" {
  description = "Hosted zone ID of the ALB, for Route53 alias records."
  value       = aws_lb.api.zone_id
}

output "rds_endpoint" {
  description = "Aurora writer endpoint."
  value       = aws_rds_cluster.aurora.endpoint
  sensitive   = true
}

output "rds_reader_endpoint" {
  description = "Aurora reader endpoint (load-balances across instances)."
  value       = aws_rds_cluster.aurora.reader_endpoint
  sensitive   = true
}

output "log_group_arn" {
  description = "CloudWatch log group ARN for the ECS service."
  value       = aws_cloudwatch_log_group.api.arn
}

output "log_group_name" {
  description = "CloudWatch log group name for the ECS service."
  value       = aws_cloudwatch_log_group.api.name
}

output "ecs_cluster_name" {
  description = "Name of the ECS cluster."
  value       = aws_ecs_cluster.main.name
}

output "ecs_service_name" {
  description = "Name of the ECS service."
  value       = aws_ecs_service.api.name
}

output "db_url_secret_arn" {
  description = "ARN of the Secrets Manager entry holding DATABASE_URL."
  value       = aws_secretsmanager_secret.db_url.arn
  sensitive   = true
}
