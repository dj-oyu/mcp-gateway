use crate::attention::HookConfig;
use crate::hook::door_file;
use serde::Deserialize;
use std::collections::BTreeMap;
use std::fs;
use std::path::{Path, PathBuf};

#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
pub struct ServerConfig {
    pub name: String,
    #[serde(default = "default_enabled")]
    pub enabled: bool,
    pub transport: String, // "stdio" | "http_proxy" | "http_direct"
    #[serde(default)]
    pub command: String,
    #[serde(default)]
    pub args: Vec<String>,
    #[serde(default)]
    pub env: BTreeMap<String, String>,
    #[serde(default)]
    pub target_url: String,
    #[serde(default)]
    pub env_file: String,
    #[serde(default)]
    pub env_key: String,
    #[serde(default)]
    pub auth_token: String,
    #[serde(default)]
    pub advertise_url: String,
    #[serde(default)]
    pub health_url: String,
    #[serde(default)]
    pub ui_url: String,
    #[serde(default)]
    pub advertise_ui_url: String,
    #[serde(default = "default_ttl")]
    pub ttl_sec: u32,
}

fn default_enabled() -> bool {
    true
}

fn default_ttl() -> u32 {
    30
}

impl ServerConfig {
    pub fn effective_ttl(&self) -> u32 {
        if (5..=300).contains(&self.ttl_sec) {
            self.ttl_sec
        } else {
            30
        }
    }

    pub fn load_backend_token(&self) -> Option<String> {
        if !self.auth_token.is_empty() {
            return Some(self.auth_token.clone());
        }
        if self.env_file.is_empty() {
            return None;
        }
        let want_key = if self.env_key.is_empty() {
            "MCP_AUTH_TOKEN"
        } else {
            self.env_key.as_str()
        };
        load_env_key(Path::new(&self.env_file), want_key)
    }
}

pub fn load_env_key(path: &Path, key: &str) -> Option<String> {
    let raw = fs::read_to_string(path).ok()?;
    for line in raw.lines() {
        let trimmed = line.trim();
        if trimmed.is_empty() || trimmed.starts_with('#') {
            continue;
        }
        if let Some((k, v)) = trimmed.split_once('=') {
            if k.trim() == key {
                let val = v.trim().trim_matches('"').trim_matches('\'');
                if !val.is_empty() {
                    return Some(val.to_string());
                }
            }
        }
    }
    None
}

pub fn load_conf_dir(dir: &Path) -> BTreeMap<String, ServerConfig> {
    let mut out = BTreeMap::new();
    let Ok(entries) = fs::read_dir(dir) else {
        return out;
    };
    let mut paths: Vec<PathBuf> = entries
        .filter_map(|e| e.ok().map(|e| e.path()))
        .filter(|p| p.is_file() && p.extension().and_then(|s| s.to_str()) == Some("json"))
        .collect();
    paths.sort();

    for path in paths {
        let Ok(raw) = fs::read_to_string(&path) else {
            continue;
        };
        if let Ok(cfg) = serde_json::from_str::<ServerConfig>(&raw) {
            if !cfg.name.is_empty() {
                out.insert(cfg.name.clone(), cfg);
            }
        }
    }
    out
}

#[derive(Debug, Clone)]
pub struct AgentConfig {
    pub gateway_url: String,
    pub internal_token: String,
    pub listen_addr: String,
    pub advertise_base_url: String,
    pub conf_dir: PathBuf,
    pub reconcile_interval_secs: u64,
    pub heartbeat_interval_secs: u64,
    pub hook: Option<HookConfig>,
}

impl AgentConfig {
    pub fn from_env() -> Result<Self, String> {
        let gateway_url = std::env::var("NODE_GATEWAY_URL")
            .unwrap_or_default()
            .trim_end_matches('/')
            .to_string();
        if gateway_url.is_empty() {
            return Err("NODE_GATEWAY_URL is required (e.g. http://100.x.y.z:9780)".to_string());
        }
        let listen_addr =
            std::env::var("NODE_LISTEN_ADDR").unwrap_or_else(|_| "127.0.0.1:9800".to_string());
        let advertise_base_url = std::env::var("NODE_ADVERTISE_BASE_URL")
            .ok()
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| format!("http://{listen_addr}"))
            .trim_end_matches('/')
            .to_string();
        let conf_dir = PathBuf::from(
            std::env::var("NODE_CONF_DIR")
                .unwrap_or_else(|_| "/etc/mcp-node-agent/conf.d".to_string()),
        );
        let internal_token = std::env::var("GW_INTERNAL_TOKEN").unwrap_or_default();
        let env = |key: &str| std::env::var(key).unwrap_or_default();
        let hook = HookConfig::parse(
            &env("NODE_NAME"),
            &env("NODE_HOOK_ADDR"),
            &env("NODE_CLIENTS_DIR"),
            door_file(),
        )?;

        Ok(Self {
            gateway_url,
            internal_token,
            listen_addr,
            advertise_base_url,
            conf_dir,
            reconcile_interval_secs: 2,
            heartbeat_interval_secs: 10,
            hook,
        })
    }
}
