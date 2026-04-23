# Aurora Serverless v2 Postgres, Multi-AZ (two instances in the two private
# subnets). `engine_mode = "provisioned"` plus
# `serverlessv2_scaling_configuration` is the current idiom for Serverless
# v2 — the legacy "serverless" engine mode is v1 and not what we want.
#
# Master password is generated here and stored in Secrets Manager (see
# secrets.tf). RDS-managed rotation wires to the master secret.

resource "aws_db_subnet_group" "aurora" {
  name       = "${var.project_name}-${var.environment}-aurora"
  subnet_ids = [for s in aws_subnet.private : s.id]

  tags = {
    Name = "${var.project_name}-${var.environment}-aurora"
  }
}

resource "random_password" "db_master" {
  length  = 32
  special = false # Aurora accepts special but pgx URL-encoding is a footgun; alnum is plenty at 32 chars.
}

resource "aws_rds_cluster" "aurora" {
  cluster_identifier = "${var.project_name}-${var.environment}"
  engine             = "aurora-postgresql"
  engine_mode        = "provisioned"
  engine_version     = "16.4"

  database_name   = "ledger"
  master_username = "ledger_admin"
  master_password = random_password.db_master.result

  db_subnet_group_name   = aws_db_subnet_group.aurora.name
  vpc_security_group_ids = [aws_security_group.rds.id]
  port                   = 5432

  storage_encrypted = true

  # Production retains a final snapshot and blocks accidental deletion;
  # dev/staging skip both so destroy-and-recreate flows stay cheap.
  deletion_protection       = var.environment == "prod"
  skip_final_snapshot       = var.environment != "prod"
  final_snapshot_identifier = var.environment == "prod" ? "${var.project_name}-${var.environment}-final-${formatdate("YYYYMMDDhhmmss", timestamp())}" : null

  backup_retention_period      = var.environment == "prod" ? 14 : 1
  preferred_backup_window      = "07:00-08:00"
  preferred_maintenance_window = "sun:08:00-sun:09:00"

  enabled_cloudwatch_logs_exports = ["postgresql"]

  serverlessv2_scaling_configuration {
    min_capacity = var.db_min_acu
    max_capacity = var.db_max_acu
  }

  # timestamp() in final_snapshot_identifier would force a diff every plan;
  # ignore it to keep plans clean.
  lifecycle {
    ignore_changes = [final_snapshot_identifier]
  }
}

resource "aws_rds_cluster_instance" "aurora" {
  for_each = toset(["a", "b"])

  identifier          = "${var.project_name}-${var.environment}-${each.key}"
  cluster_identifier  = aws_rds_cluster.aurora.id
  instance_class      = "db.serverless"
  engine              = aws_rds_cluster.aurora.engine
  engine_version      = aws_rds_cluster.aurora.engine_version
  publicly_accessible = false
}
