output "server_ip" {
  description = "The server's public IPv4 address, for SSH only."
  value       = aws_instance.server.public_ip
}

output "ssh" {
  description = "How to reach the server."
  value       = "ssh -i credentials/aws/agentgrid-deploy ubuntu@${aws_instance.server.public_ip}"
}

output "backup_bucket" {
  description = "Where deploy/aws/backup.sh copies backups when BACKUP_BUCKET is set to this."
  value       = length(aws_s3_bucket.backups) == 0 ? "" : aws_s3_bucket.backups[0].bucket
}
