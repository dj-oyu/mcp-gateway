use std::io::{self, BufRead, BufReader, Read, Write};
use std::net::{TcpStream, ToSocketAddrs};
use std::time::Duration;

pub const MAX_BODY_BYTES: usize = 4 * 1024 * 1024;
const MAX_HEADER_LINES: usize = 64;

#[derive(Debug)]
pub struct HttpRequest {
    pub method: String,
    pub path: String,
    pub headers: Vec<(String, String)>,
    pub body: Vec<u8>,
}

#[derive(Debug)]
pub struct HttpResponse {
    pub status: u16,
    pub content_type: String,
    pub extra_headers: Vec<(String, String)>,
    pub body: Vec<u8>,
}

impl HttpResponse {
    pub fn json(status: u16, body: Vec<u8>) -> Self {
        Self {
            status,
            content_type: "application/json".to_string(),
            extra_headers: Vec::new(),
            body,
        }
    }

    pub fn text(status: u16, body: &str) -> Self {
        Self {
            status,
            content_type: "text/plain; charset=utf-8".to_string(),
            extra_headers: Vec::new(),
            body: body.as_bytes().to_vec(),
        }
    }
}

pub fn read_request(stream: &TcpStream) -> io::Result<HttpRequest> {
    let mut reader = BufReader::new(stream);
    let mut request_line = String::new();
    let n = reader.read_line(&mut request_line)?;
    if n == 0 {
        return Err(io::Error::new(io::ErrorKind::UnexpectedEof, "empty request"));
    }
    let mut parts = request_line.split_whitespace();
    let method = parts
        .next()
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "missing method"))?
        .to_string();
    let path = parts
        .next()
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "missing path"))?
        .to_string();

    let mut headers = Vec::new();
    let mut content_length: usize = 0;
    let mut is_chunked = false;

    for _ in 0..MAX_HEADER_LINES {
        let mut line = String::new();
        reader.read_line(&mut line)?;
        let trimmed = line.trim_end_matches(['\r', '\n']);
        if trimmed.is_empty() {
            break;
        }
        if let Some((k, v)) = trimmed.split_once(':') {
            let k_lower = k.trim().to_ascii_lowercase();
            let v_trim = v.trim().to_string();
            if k_lower == "content-length" {
                content_length = v_trim.parse::<usize>().unwrap_or(0);
            } else if k_lower == "transfer-encoding"
                && v_trim.to_ascii_lowercase().contains("chunked")
            {
                is_chunked = true;
            }
            headers.push((k_lower, v_trim));
        }
    }

    let body = if is_chunked {
        read_chunked_body(&mut reader)?
    } else if content_length > 0 {
        if content_length > MAX_BODY_BYTES {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "request body exceeds 4 MiB limit",
            ));
        }
        let mut buf = vec![0u8; content_length];
        reader.read_exact(&mut buf)?;
        buf
    } else {
        Vec::new()
    };

    Ok(HttpRequest {
        method,
        path,
        headers,
        body,
    })
}

fn read_chunked_body<R: BufRead>(reader: &mut R) -> io::Result<Vec<u8>> {
    let mut out = Vec::new();
    loop {
        let mut size_line = String::new();
        reader.read_line(&mut size_line)?;
        let hex_str = size_line.trim().split(';').next().unwrap_or("0");
        let chunk_size = usize::from_str_radix(hex_str, 16)
            .map_err(|_| io::Error::new(io::ErrorKind::InvalidData, "invalid chunk size"))?;
        if chunk_size == 0 {
            let mut trailer = String::new();
            let _ = reader.read_line(&mut trailer);
            break;
        }
        if out.len().saturating_add(chunk_size) > MAX_BODY_BYTES {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "chunked body exceeds 4 MiB limit",
            ));
        }
        let start = out.len();
        out.resize(start + chunk_size, 0);
        reader.read_exact(&mut out[start..])?;
        let mut crlf = [0u8; 2];
        let _ = reader.read_exact(&mut crlf);
    }
    Ok(out)
}

pub fn write_response(stream: &mut TcpStream, resp: &HttpResponse) -> io::Result<()> {
    let reason = match resp.status {
        200 => "OK",
        202 => "Accepted",
        204 => "No Content",
        400 => "Bad Request",
        401 => "Unauthorized",
        403 => "Forbidden",
        404 => "Not Found",
        405 => "Method Not Allowed",
        502 => "Bad Gateway",
        _ => "Error",
    };
    let mut head = format!(
        "HTTP/1.1 {} {}\r\nContent-Type: {}\r\nContent-Length: {}\r\nConnection: close\r\n",
        resp.status,
        reason,
        resp.content_type,
        resp.body.len()
    );
    for (k, v) in &resp.extra_headers {
        head.push_str(&format!("{k}: {v}\r\n"));
    }
    head.push_str("\r\n");
    stream.write_all(head.as_bytes())?;
    if !resp.body.is_empty() {
        stream.write_all(&resp.body)?;
    }
    stream.flush()
}

#[derive(Debug, Clone)]
pub struct ParsedUrl {
    pub host: String,
    pub port: u16,
    pub path: String,
}

pub fn parse_http_url(raw: &str) -> Result<ParsedUrl, String> {
    let rest = raw
        .strip_prefix("http://")
        .ok_or_else(|| format!("only plain http:// is supported on Tailnet/LAN: {raw}"))?;
    parse_url_parts(rest, 80, raw)
}

fn parse_url_parts(rest: &str, default_port: u16, raw: &str) -> Result<ParsedUrl, String> {
    let (host_port, path) = match rest.find('/') {
        Some(idx) => (&rest[..idx], rest[idx..].to_string()),
        None => (rest, "/".to_string()),
    };
    let (host, port) = match host_port.rsplit_once(':').filter(|_| !host_port.ends_with(']')) {
        Some((h, p)) => (
            h.to_string(),
            p.parse::<u16>()
                .map_err(|_| format!("invalid port in {raw}"))?,
        ),
        None => (host_port.to_string(), default_port),
    };
    if host.is_empty() {
        return Err(format!("missing host in {raw}"));
    }
    Ok(ParsedUrl { host, port, path })
}

/// Streams an HTTP/1.1 request to `base_url + subpath` and pipes the raw HTTP response
/// directly back to `downstream` without buffering (supports SSE `text/event-stream`).
pub fn proxy_http_stream(
    req: &HttpRequest,
    base_url: &str,
    subpath: &str,
    downstream: &mut TcpStream,
) -> io::Result<()> {
    let parsed = parse_http_url(base_url)
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))?;
    let mut upstream = connect(&parsed.host, parsed.port, Duration::from_secs(5))?;
    let _ = upstream.set_write_timeout(Some(Duration::from_secs(10)));
    // Allow long-lived SSE streams without premature read timeouts.
    let _ = upstream.set_read_timeout(None);
    let _ = downstream.set_write_timeout(Some(Duration::from_secs(30)));

    let host_hdr = if parsed.port == 80 {
        parsed.host.clone()
    } else {
        format!("{}:{}", parsed.host, parsed.port)
    };
    let target_path = if subpath.is_empty() {
        "/".to_string()
    } else if subpath.starts_with('/') {
        subpath.to_string()
    } else {
        format!("/{subpath}")
    };

    let mut head = format!(
        "{} {} HTTP/1.1\r\nHost: {}\r\nConnection: close\r\n",
        req.method, target_path, host_hdr
    );
    if !req.body.is_empty() {
        head.push_str(&format!("Content-Length: {}\r\n", req.body.len()));
    }
    for (k, v) in &req.headers {
        match k.as_str() {
            "content-type" | "accept" | "x-csrf-token" | "last-event-id" | "cache-control" => {
                head.push_str(&format!("{k}: {v}\r\n"));
            }
            _ => {}
        }
    }
    head.push_str("\r\n");
    upstream.write_all(head.as_bytes())?;
    if !req.body.is_empty() {
        upstream.write_all(&req.body)?;
    }
    upstream.flush()?;

    let mut buf = [0u8; 4096];
    loop {
        match upstream.read(&mut buf) {
            Ok(0) => break,
            Ok(n) => {
                downstream.write_all(&buf[..n])?;
                downstream.flush()?;
            }
            Err(e) if e.kind() == io::ErrorKind::Interrupted => continue,
            Err(_) => break,
        }
    }
    Ok(())
}

/// Tries every address of the name. "localhost" may be ::1 first, while most servers have 127.0.0.1
/// only, and Windows takes two seconds to find that out.
fn connect(host: &str, port: u16, timeout: Duration) -> io::Result<TcpStream> {
    let mut last = io::Error::new(io::ErrorKind::AddrNotAvailable, "no resolved address");
    let mut addrs: Vec<_> = format!("{host}:{port}").to_socket_addrs()?.collect();
    if host == "localhost" {
        addrs.sort_by_key(|a| a.is_ipv6());
    }
    for addr in addrs {
        match TcpStream::connect_timeout(&addr, timeout) {
            Ok(stream) => return Ok(stream),
            Err(e) => last = e,
        }
    }
    Err(last)
}

pub fn tcp_health_check(raw_url: &str, timeout: Duration) -> bool {
    let parsed = match raw_url.strip_prefix("https://") {
        Some(rest) => parse_url_parts(rest, 443, raw_url),
        None => parse_http_url(raw_url),
    };
    let Ok(parsed) = parsed else {
        return false;
    };
    connect(&parsed.host, parsed.port, timeout).is_ok()
}

pub fn send_http_request(
    method: &str,
    raw_url: &str,
    headers: &[(&str, &str)],
    body: &[u8],
    timeout: Duration,
) -> io::Result<HttpResponse> {
    let parsed = parse_http_url(raw_url)
        .map_err(|e| io::Error::new(io::ErrorKind::InvalidInput, e))?;
    let mut stream = connect(&parsed.host, parsed.port, timeout)?;
    stream.set_read_timeout(Some(timeout))?;
    stream.set_write_timeout(Some(timeout))?;

    let host_hdr = if parsed.port == 80 {
        parsed.host.clone()
    } else {
        format!("{}:{}", parsed.host, parsed.port)
    };
    let mut req = format!(
        "{method} {} HTTP/1.1\r\nHost: {host_hdr}\r\nConnection: close\r\nContent-Length: {}\r\n",
        parsed.path,
        body.len()
    );
    for (k, v) in headers {
        req.push_str(&format!("{k}: {v}\r\n"));
    }
    req.push_str("\r\n");
    stream.write_all(req.as_bytes())?;
    if !body.is_empty() {
        stream.write_all(body)?;
    }
    stream.flush()?;

    let mut reader = BufReader::new(stream);
    let mut status_line = String::new();
    reader.read_line(&mut status_line)?;
    let status = status_line
        .split_whitespace()
        .nth(1)
        .and_then(|s| s.parse::<u16>().ok())
        .ok_or_else(|| io::Error::new(io::ErrorKind::InvalidData, "invalid http status line"))?;

    let mut content_type = "application/json".to_string();
    let mut extra_headers = Vec::new();
    let mut content_length: Option<usize> = None;
    let mut is_chunked = false;

    for _ in 0..MAX_HEADER_LINES {
        let mut line = String::new();
        reader.read_line(&mut line)?;
        let trimmed = line.trim_end_matches(['\r', '\n']);
        if trimmed.is_empty() {
            break;
        }
        if let Some((k, v)) = trimmed.split_once(':') {
            let kl = k.trim().to_ascii_lowercase();
            let vt = v.trim().to_string();
            match kl.as_str() {
                "content-type" => content_type = vt,
                "content-length" => content_length = vt.parse::<usize>().ok(),
                "transfer-encoding" if vt.to_ascii_lowercase().contains("chunked") => {
                    is_chunked = true;
                }
                "mcp-session-id" | "mcp-protocol-version" => {
                    extra_headers.push((k.trim().to_string(), vt));
                }
                _ => {}
            }
        }
    }

    let resp_body = if is_chunked {
        read_chunked_body(&mut reader)?
    } else if let Some(len) = content_length {
        if len > MAX_BODY_BYTES {
            return Err(io::Error::new(
                io::ErrorKind::InvalidData,
                "response exceeds 4 MiB limit",
            ));
        }
        let mut buf = vec![0u8; len];
        reader.read_exact(&mut buf)?;
        buf
    } else {
        let mut buf = Vec::new();
        reader.take((MAX_BODY_BYTES + 1) as u64).read_to_end(&mut buf)?;
        if buf.len() > MAX_BODY_BYTES {
            buf.truncate(MAX_BODY_BYTES);
        }
        buf
    };

    Ok(HttpResponse {
        status,
        content_type,
        extra_headers,
        body: resp_body,
    })
}
