export interface APIKey {
  id: number;
  secret: string;
  name: string;
  daily_token_limit: number;
  disabled: boolean;
  created_at: string;
}

export interface ModelRow {
  model: string;
  provider: string;
  display_name?: string;
  free?: boolean;
}

export interface CheckinRow {
  provider: string;
  account: string;
  status: string;
  detail: string;
}

export interface PoolRow {
  provider: string;
  account: string;
  cooldown_until?: string;
}

export interface LoginStatus {
  state: "idle" | "pending" | "success" | "error" | "expired";
  auth_url?: string;
  detail?: string;
  account_index: number;
  account_total: number;
}

export interface UsageResp {
  keys: {
    id: number;
    secret: string;
    name: string;
    daily_token_limit: number;
    disabled: boolean;
    used_today: number;
  }[];
  daily: { day: string; reqs: number; tokens: number }[];
}

export interface RequestLog {
  id: number;
  key_secret: string;
  provider: string;
  account: string;
  model: string;
  status: string;
  prompt_tokens: number;
  completion_tokens: number;
  ts: string;
}

export interface CheckinLog {
  id: number;
  provider: string;
  account: string;
  status: string;
  detail: string;
  day: string;
  ts: string;
}

export interface ConfigResp {
  raw: string;
  mtime: string;
  path: string;
}

export interface LedgerEntry {
  id: number;
  vendor: string;
  base_url: string;
  model_id: string;
  api_key: string;
  note: string;
  created_at: string;
  updated_at: string;
}

export interface BalanceRow {
  provider: string;
  account: string;
  state: "ok" | "unsupported" | "error";
  remaining: number;
  total: number;
  used: number;
  unit?: string;
  detail?: string;
}
