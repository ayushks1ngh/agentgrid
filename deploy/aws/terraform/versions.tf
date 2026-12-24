terraform {
  required_version = ">= 1.9"
  # State lives with the other secrets, out of git (credentials/ is ignored).
  backend "local" {
    path = "../../../credentials/aws/terraform.tfstate"
  }
  required_providers {
    aws = { source = "hashicorp/aws", version = "~> 5.80" }
  }
}

provider "aws" {
  region = var.region
  default_tags {
    tags = { Project = "agentgrid", ManagedBy = "terraform" }
  }
}
