mod agent;
mod config;
mod http1;
mod stdio;

use crate::agent::NodeAgent;
use crate::config::AgentConfig;
use crate::http1::{read_request, write_response};
use std::net::TcpListener;
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

fn main() {
    let cfg = match AgentConfig::from_env() {
        Ok(c) => c,
        Err(e) => {
            eprintln!("mcp-node-agent config error: {e}");
            std::process::exit(1);
        }
    };

    let listen_addr = cfg.listen_addr.clone();
    let rec_every = Duration::from_secs(cfg.reconcile_interval_secs);
    let hb_every = Duration::from_secs(cfg.heartbeat_interval_secs);

    let agent = Arc::new(NodeAgent::new(cfg.clone()));

    // Background reconcile & heartbeat loop (single lightweight thread)
    let bg_agent = Arc::clone(&agent);
    thread::spawn(move || {
        bg_agent.reconcile();
        bg_agent.sync_heartbeats();
        let mut last_hb = Instant::now();
        loop {
            thread::sleep(rec_every);
            bg_agent.reconcile();
            if last_hb.elapsed() >= hb_every {
                bg_agent.sync_heartbeats();
                last_hb = Instant::now();
            }
        }
    });

    let listener = match TcpListener::bind(&listen_addr) {
        Ok(l) => l,
        Err(e) => {
            eprintln!("mcp-node-agent bind {listen_addr} failed: {e}");
            std::process::exit(1);
        }
    };
    eprintln!(
        "mcp-node-agent listening on {} (advertise={}, gateway={}, conf.d={})",
        listen_addr,
        cfg.advertise_base_url,
        cfg.gateway_url,
        cfg.conf_dir.display()
    );

    for stream in listener.incoming().flatten() {
        let req_agent = Arc::clone(&agent);
        thread::spawn(move || {
            let mut stream = stream;
            let _ = stream.set_read_timeout(Some(Duration::from_secs(30)));
            let _ = stream.set_write_timeout(Some(Duration::from_secs(30)));
            if let Ok(req) = read_request(&stream) {
                let resp = req_agent.handle_http(&req);
                let _ = write_response(&mut stream, &resp);
            }
        });
    }
}
