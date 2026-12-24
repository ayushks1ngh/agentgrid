# Everything that may change lives here, with a default. Override any of them in
# terraform.tfvars (git-ignored) or with TF_VAR_<name>.

variable "region" {
  description = "AWS region. Mumbai is closest to Indian users."
  type        = string
  default     = "ap-south-1"
}

variable "name" {
  description = "Name used for the server, its firewall and its key."
  type        = string
  default     = "agentgrid"
}

variable "instance_type" {
  description = "Server size. t4g.small (2 ARM CPUs, 2 GB) fits the demo stack; t4g.medium doubles memory."
  type        = string
  default     = "t4g.small"
}

variable "disk_gb" {
  description = "Root disk size in GB (gp3)."
  type        = number
  default     = 20
}

variable "ssh_public_key_path" {
  description = "Public half of the key used to reach the server over SSH."
  type        = string
  default     = "../../../credentials/aws/agentgrid-deploy.pub"
}

variable "ssh_allowed_cidrs" {
  description = "Addresses allowed to SSH in, such as your own IP as x.x.x.x/32. Web traffic never needs an open port: it arrives through the Cloudflare tunnel."
  type        = list(string)
}

variable "budget_monthly_usd" {
  description = "Monthly AWS budget; alerts go out at 50% and 100% of it, and when the forecast passes it."
  type        = number
  default     = 20
}

variable "alert_email" {
  description = "Where budget alerts go. Kept out of the repository: set it in terraform.tfvars."
  type        = string
}

variable "backup_bucket" {
  description = "An S3 bucket for database backups (ADR-100), such as agentgrid-backups-<something unique>. Empty: none is made."
  type        = string
  default     = ""
}

variable "backup_days" {
  description = "How long a backup stays in the bucket."
  type        = number
  default     = 35
}
