provider "aws" {
  region = var.region

  # Default tags propagate to every taggable resource managed by this
  # provider. Per-resource tag maps are deliberately avoided — DESIGN.md §9
  # says "Tag everything with the default-tags block" and consistency beats
  # sprinkled overrides.
  default_tags {
    tags = {
      Project     = var.project_name
      Environment = var.environment
      ManagedBy   = "terraform"
      Component   = "ledger"
    }
  }
}
