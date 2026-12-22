import type { BuildStatus } from "./build";

export interface JobManagedImageConfig {
  enabled: boolean;
  managed_image_name: string;
  pipeline_path: string;
  write_credential_id: string;
  bot_branch_prefix: string;
  commit_author_name: string;
  commit_author_email: string;
  created_at: string;
  updated_at: string;
}

export interface JobLatestBuild {
  id: string;
  build_number: number;
  status: BuildStatus;
  created_at: string;
  finished_at?: string | null;
  error_message?: string | null;
}

export interface JobRegisteredRepositorySummary {
  id: string;
  connection_id: string;
  owner: string;
  name: string;
  full_name: string;
  web_url: string;
  default_branch?: string | null;
  archived: boolean;
  disabled: boolean;
}

export interface Job {
  id: string;
  project_id: string;
  name: string;
  slug?: string | null;
  description?: string | null;
  priority: number;
  repository_id?: string | null;
  repository_url: string;
  repository?: JobRegisteredRepositorySummary | null;
  default_ref: string;
  push_enabled: boolean;
  pull_request_enabled: boolean;
  push_branch?: string | null;
  pipeline_yaml: string;
  pipeline_path?: string | null;
  managed_image?: JobManagedImageConfig | null;
  latest_build?: JobLatestBuild | null;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

export interface CreateJobManagedImageConfigRequest {
  enabled: boolean;
  managed_image_name: string;
  pipeline_path: string;
  write_credential_id: string;
  bot_branch_prefix?: string;
  commit_author_name?: string;
  commit_author_email?: string;
}

export interface UpdateJobManagedImageConfigRequest {
  enabled?: boolean;
  managed_image_name?: string;
  pipeline_path?: string;
  write_credential_id?: string;
  bot_branch_prefix?: string;
  commit_author_name?: string;
  commit_author_email?: string;
}

export interface JobListResponse {
  jobs: Job[];
}

export type CreateJobRepositorySource =
  | { repository_url: string; scm_repository?: never }
  | {
      repository_url?: never;
      scm_repository: {
        connection_id: string;
        provider_repository_id: string;
      };
    };

export type CreateJobRequest = CreateJobRepositorySource & {
  project_id: string;
  name: string;
  priority?: number;
  default_ref: string;
  push_enabled?: boolean;
  pull_request_enabled?: boolean;
  push_branch?: string;
  pipeline_yaml?: string;
  pipeline_path?: string;
  managed_image?: CreateJobManagedImageConfigRequest;
  enabled?: boolean;
};

export interface UpdateJobRequest {
  name?: string;
  priority?: number;
  repository_url?: string;
  default_ref?: string;
  push_enabled?: boolean;
  pull_request_enabled?: boolean;
  push_branch?: string;
  pipeline_yaml?: string;
  pipeline_path?: string;
  managed_image?: UpdateJobManagedImageConfigRequest | null;
  enabled?: boolean;
}
