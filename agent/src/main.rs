mod agent;
mod agy;
mod antigravity;
mod apps;
mod attention;
mod claude;
mod codex;
mod config;
mod hook;
mod http1;
mod images;
mod merged;
mod stdio;
mod rollout;
mod talk;
mod terminal;
mod talk_link;
mod ws;

use crate::agent::NodeAgent;
use crate::config::AgentConfig;
use crate::http1::read_request;
use std::net::TcpListener;
use std::sync::Arc;
use std::thread;
use std::time::{Duration, Instant};

fn main() {
    let args: Vec<String> = std::env::args().skip(1).collect();
    if args.first().is_some_and(|a| a == "version") {
        println!("{}", talk_link::BUILD);
        return;
    }
    if args.first().is_some_and(|a| a == "hook") {
        hook::run(&args[1..]);
    }
    if args.first().is_some_and(|a| a == "hooks") {
        std::process::exit(apps::run(&args[1..]));
    }
    if args.first().is_some_and(|a| a == "antigravity") {
        std::process::exit(antigravity::run(&args[1..]));
    }
    if args.first().is_some_and(|a| a == "talk") {
        std::process::exit(talk::run(&args[1..]));
    }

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

    if let Some(hook) = cfg.hook.clone() {
        attention::start(hook, &cfg.gateway_url, &cfg.internal_token);
    }

    talk_link::start();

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
                req_agent.handle_connection(&req, &mut stream);
            }
        });
    }
}
