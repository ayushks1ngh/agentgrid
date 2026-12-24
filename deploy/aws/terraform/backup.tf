# Database backups off the server and off Neon (ADR-100): a private, versioned, encrypted bucket
# that keeps each backup for backup_days. deploy/aws/backup.sh writes to it when BACKUP_BUCKET is
# set. Nothing here exists until backup_bucket is set in terraform.tfvars.

resource "aws_s3_bucket" "backups" {
  count  = var.backup_bucket == "" ? 0 : 1
  bucket = var.backup_bucket
  tags   = { Name = "${var.name}-backups" }
}

resource "aws_s3_bucket_public_access_block" "backups" {
  count                   = length(aws_s3_bucket.backups)
  bucket                  = aws_s3_bucket.backups[0].id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_versioning" "backups" {
  count  = length(aws_s3_bucket.backups)
  bucket = aws_s3_bucket.backups[0].id
  versioning_configuration {
    status = "Enabled" # an overwritten or deleted backup can still be recovered for a while
  }
}

resource "aws_s3_bucket_server_side_encryption_configuration" "backups" {
  count  = length(aws_s3_bucket.backups)
  bucket = aws_s3_bucket.backups[0].id
  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256" # on top of the backup's own encryption; no KMS key to pay for
    }
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "backups" {
  count  = length(aws_s3_bucket.backups)
  bucket = aws_s3_bucket.backups[0].id
  rule {
    id     = "expire"
    status = "Enabled"
    filter {
      prefix = "db/"
    }
    expiration {
      days = var.backup_days
    }
    noncurrent_version_expiration {
      noncurrent_days = 7
    }
  }
}
