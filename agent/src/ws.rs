//! The client half of WebSocket (RFC 6455), as far as `codex app-server proxy` needs it.
//! The other end is a program of the same user on the same machine, so masks need not be random.

use std::io::{BufRead, Error, ErrorKind, Read, Result, Write};

/// Larger messages end the connection. A page of history may carry pictures.
const MAX_MESSAGE: usize = 64 << 20;

fn bad(why: &str) -> Error {
    Error::new(ErrorKind::InvalidData, why)
}

pub fn handshake(r: &mut impl BufRead, w: &mut impl Write) -> Result<()> {
    w.write_all(
        b"GET / HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\
          Sec-WebSocket-Key: bWNwLW5vZGUtYWdlbnQuLg==\r\nSec-WebSocket-Version: 13\r\n\r\n",
    )?;
    w.flush()?;
    let mut first = String::new();
    let mut line = String::new();
    for _ in 0..100 {
        line.clear();
        r.by_ref().take(8192).read_line(&mut line)?;
        if !line.ends_with('\n') {
            return Err(bad("the connection ended in the handshake"));
        }
        if first.is_empty() {
            first = line.clone();
        } else if line.trim().is_empty() {
            return if first.split(' ').nth(1) == Some("101") { Ok(()) } else { Err(bad(first.trim())) };
        }
    }
    Err(bad("too many headers"))
}

pub fn write_frame(w: &mut impl Write, opcode: u8, body: &[u8]) -> Result<()> {
    const MASK: [u8; 4] = [0x5A, 0xC3, 0x96, 0x2D];
    let mut f = vec![0x80 | opcode];
    match body.len() {
        n if n < 126 => f.push(0x80 | n as u8),
        n if n < 65536 => {
            f.push(0x80 | 126);
            f.extend((n as u16).to_be_bytes());
        }
        n => {
            f.push(0x80 | 127);
            f.extend((n as u64).to_be_bytes());
        }
    }
    f.extend(MASK);
    f.extend(body.iter().zip(MASK.iter().cycle()).map(|(b, m)| b ^ m));
    w.write_all(&f)?;
    w.flush()
}

/// The next text message, or None once the server has closed. `pong` answers pings.
pub fn read_message(r: &mut impl Read, pong: &mut impl FnMut(&[u8]) -> Result<()>) -> Result<Option<Vec<u8>>> {
    let mut message: Option<Vec<u8>> = None;
    loop {
        let mut head = [0u8; 2];
        r.read_exact(&mut head)?;
        if head[1] & 0x80 != 0 {
            return Err(bad("a server must not mask"));
        }
        let size = match head[1] {
            126 => {
                let mut b = [0u8; 2];
                r.read_exact(&mut b)?;
                u64::from(u16::from_be_bytes(b))
            }
            127 => {
                let mut b = [0u8; 8];
                r.read_exact(&mut b)?;
                u64::from_be_bytes(b)
            }
            n => u64::from(n),
        };
        if size > (MAX_MESSAGE - message.as_ref().map_or(0, Vec::len)) as u64 {
            return Err(bad("the message is too large"));
        }
        // Grows with what arrives, not with what was announced.
        let mut body = Vec::new();
        if r.by_ref().take(size).read_to_end(&mut body)? as u64 != size {
            return Err(ErrorKind::UnexpectedEof.into());
        }
        match (head[0] & 0x0F, &mut message) {
            (0x1, None) => message = Some(body),
            (0x0, Some(m)) => m.extend(body),
            (0x8, _) => return Ok(None),
            (0x9, _) => {
                pong(&body)?;
                continue;
            }
            (0xA, _) => continue,
            _ => return Err(bad("unexpected frame")),
        }
        if head[0] & 0x80 != 0 {
            return Ok(message);
        }
    }
}

#[cfg(test)]
#[path = "ws_tests.rs"]
mod tests;
