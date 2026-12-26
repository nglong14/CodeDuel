"""CodeDuel Environment Stack Entry Point (dev and prod).

Orchestrates provisioning of:
- Scoped PostgreSQL role, credentials, and connection DSN.
- Logical Redis URL for the environment.
- Kubernetes Namespace (enforcing Pod Security Standards 'restricted').
- Kubernetes Secret 'codeduel-secrets' (JWT_SECRET, POSTGRES_DSN, REDIS_URL, NATS_URL).
- CloudWatch Log Group for the environment (written by the shared stack's
  Fluent Bit DaemonSet).
"""

import sys
from pathlib import Path

import pulumi

sys.path.insert(0, str(Path(__file__).resolve().parents[2]))

from database import configure_environment_database, create_database_bootstrap_job
from k8s_secrets import configure_k8s_secrets
from log_groups import create_environment_log_group
from stack_refs import load_shared_stack_outputs

# 1. Read Stack Configuration
config = pulumi.Config()
env_name = config.require("env")
if env_name not in ("dev", "prod") or pulumi.get_stack() != env_name:
    raise ValueError("env must be dev or prod and match the selected Pulumi stack")
redis_db_index = config.require_int("redis_db_index")
db_name = config.require("db_name")
db_user = config.require("db_user")
log_retention_days = config.get_int("log_retention_days") or (30 if env_name == "prod" else 7)
shared_stack_ref_name = config.get("shared_stack_ref") or "organization/codeduel-shared/shared"

# 2. Read Outputs from Shared Stack (VPC, EKS, RDS, ElastiCache, ECR)
shared_outputs = load_shared_stack_outputs(shared_stack_ref_name)

# 3. Configure Database Credentials & Scoped DSN
db_res = configure_environment_database(
    env_name=env_name,
    db_name=db_name,
    db_user=db_user,
    rds_address=shared_outputs.rds_address,
    rds_port=shared_outputs.rds_port,
)

# 4. Construct Redis URL for the Environment Logical DB Index
redis_url = pulumi.Output.all(
    shared_outputs.elasticache_address,
    shared_outputs.elasticache_port,
).apply(
    lambda args: f"redis://{args[0]}:{args[1]}/{redis_db_index}"
)

# 5. Provision Kubernetes Namespace and 'codeduel-secrets' Secret
k8s_res = configure_k8s_secrets(
    env_name=env_name,
    cluster_name=shared_outputs.eks_cluster_name,
    cluster_endpoint=shared_outputs.eks_cluster_endpoint,
    cluster_ca_data=shared_outputs.eks_cluster_ca_data,
    postgres_dsn=db_res.postgres_dsn,
    redis_url=redis_url,
    nats_url=config.require_secret("nats_url"),
)

# 6. Execute in-cluster Database & User Bootstrap Job (on app nodes)
db_bootstrap_job = create_database_bootstrap_job(
    env_name=env_name,
    db_name=db_name,
    db_user=db_user,
    db_password=db_res.db_password.result,
    rds_address=shared_outputs.rds_address,
    rds_port=shared_outputs.rds_port,
    rds_master_username=shared_outputs.rds_master_username,
    rds_master_password=shared_outputs.rds_master_password,
    namespace=k8s_res.namespace.metadata.name,
    k8s_provider=k8s_res.provider,
)

# 7. CloudWatch Log Group (Fluent Bit in the shared stack writes pod logs here)
log_group = create_environment_log_group(
    env_name=env_name,
    namespace=f"codeduel-{env_name}",
    retention_days=log_retention_days,
)

# 8. Export Stack Outputs
pulumi.export("env", env_name)
pulumi.export("namespace", k8s_res.namespace.metadata.name)
pulumi.export("db_name", db_name)
pulumi.export("db_user", db_user)
pulumi.export("postgres_dsn", db_res.postgres_dsn)
pulumi.export("redis_url", redis_url)
pulumi.export("jwt_secret", pulumi.Output.secret(k8s_res.jwt_secret.result))
pulumi.export("log_group_name", log_group.name)
