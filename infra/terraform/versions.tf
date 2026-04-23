terraform {
  required_version = ">= 1.6.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = "~> 5.0"
    }
    random = {
      source  = "hashicorp/random"
      version = "~> 3.6"
    }
  }

  # Remote state is intentionally left for the operator to configure. Every
  # team has its own backend conventions (S3 bucket naming, KMS key, DynamoDB
  # locking table, workspace/env layout). Uncomment and fill in to adopt.
  #
  # backend "s3" {
  #   bucket         = "supercool-terraform-state"
  #   key            = "ledger/terraform.tfstate"
  #   region         = "us-east-1"
  #   dynamodb_table = "supercool-terraform-locks"
  #   encrypt        = true
  # }
}
