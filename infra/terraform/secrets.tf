# The DB URL secret is what ECS hydrates into $DATABASE_URL at task start
# (see ecs.tf). Shape matches what pgx expects:
#   postgres://<user>:<pass>@<host>:<port>/<db>?sslmode=require
#
# A separate "master secret" for the DB credentials (user/pass/host/port/db
# as JSON fields) powers RDS-managed rotation. The URL secret is derived
# from it but rotated manually — rotating the URL string in place would
# require a Lambda, which is out of scope for the submission.

resource "aws_secretsmanager_secret" "db_master" {
  name                    = "${var.project_name}/${var.environment}/db-master"
  description             = "Aurora master credentials for ${var.project_name} ${var.environment}."
  recovery_window_in_days = var.environment == "prod" ? 30 : 0
}

resource "aws_secretsmanager_secret_version" "db_master" {
  secret_id = aws_secretsmanager_secret.db_master.id
  secret_string = jsonencode({
    engine   = "postgres"
    host     = aws_rds_cluster.aurora.endpoint
    port     = aws_rds_cluster.aurora.port
    username = aws_rds_cluster.aurora.master_username
    password = random_password.db_master.result
    dbname   = aws_rds_cluster.aurora.database_name
  })
}

resource "aws_secretsmanager_secret" "db_url" {
  name                    = "${var.project_name}/${var.environment}/database-url"
  description             = "DATABASE_URL consumed by the ledger container at task start."
  recovery_window_in_days = var.environment == "prod" ? 30 : 0
}

resource "aws_secretsmanager_secret_version" "db_url" {
  secret_id = aws_secretsmanager_secret.db_url.id
  secret_string = format(
    "postgres://%s:%s@%s:%d/%s?sslmode=require",
    aws_rds_cluster.aurora.master_username,
    random_password.db_master.result,
    aws_rds_cluster.aurora.endpoint,
    aws_rds_cluster.aurora.port,
    aws_rds_cluster.aurora.database_name,
  )
}

# RDS-managed rotation on the master secret. The managed rotation runs
# inside the RDS subnet group so no Lambda VPC config is needed from us.
resource "aws_secretsmanager_secret_rotation" "db_master" {
  secret_id = aws_secretsmanager_secret.db_master.id

  rotate_immediately = false

  rotation_rules {
    automatically_after_days = 30
  }

  depends_on = [aws_secretsmanager_secret_version.db_master]
}
