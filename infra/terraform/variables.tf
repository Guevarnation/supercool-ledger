variable "project_name" {
  description = "Short project identifier, used to name and tag resources."
  type        = string
  default     = "supercool-ledger"
}

variable "environment" {
  description = "Deployment environment — drives deletion protection, snapshots, etc."
  type        = string
  default     = "prod"

  validation {
    condition     = contains(["dev", "staging", "prod"], var.environment)
    error_message = "environment must be one of: dev, staging, prod."
  }
}

variable "region" {
  description = "AWS region to deploy into."
  type        = string
  default     = "us-east-1"
}

variable "vpc_cidr" {
  description = "CIDR block for the VPC."
  type        = string
  default     = "10.40.0.0/16"
}

variable "container_image" {
  description = "Fully qualified container image URI (e.g. ECR repo + tag) for the ledger API. Passed in from CI."
  type        = string
}

variable "acm_certificate_arn" {
  description = "ARN of the ACM certificate to attach to the ALB HTTPS listener."
  type        = string
}

variable "desired_count" {
  description = "Baseline ECS task count — the service autoscales between min/max_capacity."
  type        = number
  default     = 2
}

variable "min_capacity" {
  description = "Minimum ECS task count for the autoscaling target."
  type        = number
  default     = 2
}

variable "max_capacity" {
  description = "Maximum ECS task count for the autoscaling target."
  type        = number
  default     = 10
}

variable "task_cpu" {
  description = "Fargate task CPU units (256 = 0.25 vCPU, 512 = 0.5 vCPU, 1024 = 1 vCPU)."
  type        = number
  default     = 512
}

variable "task_memory" {
  description = "Fargate task memory in MiB."
  type        = number
  default     = 1024
}

variable "db_min_acu" {
  description = "Aurora Serverless v2 minimum capacity in ACUs."
  type        = number
  default     = 0.5
}

variable "db_max_acu" {
  description = "Aurora Serverless v2 maximum capacity in ACUs."
  type        = number
  default     = 4
}

variable "log_retention_days" {
  description = "CloudWatch log retention for the ECS service."
  type        = number
  default     = 30
}

variable "waf_rate_limit_per_5min" {
  description = "WAF rate-based rule threshold — requests per IP per 5 minutes before block."
  type        = number
  default     = 2000
}
