use super::*;
use std::io::Cursor;

fn frame(first: u8, body: &[u8]) -> Vec<u8> {
    let mut f = vec![first];
    match body.len() {
        n if n < 126 => f.push(n as u8),
        n if n < 65536 => {
            f.push(126);
            f.extend((n as u16).to_be_bytes());
        }
        n => {
            f.push(127);
            f.extend((n as u64).to_be_bytes());
        }
    }
    f.extend(body);
    f
}

#[test]
fn reads_every_length_and_joins_fragments() {
    let (mid, big) = ("m".repeat(300), "b".repeat(70_000));
    let wire = [
        frame(0x81, b"small"),
        frame(0x81, mid.as_bytes()),
        frame(0x81, big.as_bytes()),
        frame(0x01, "分".as_bytes()),
        frame(0x89, b"hi"), // a ping may come between fragments
        frame(0x80, "割".as_bytes()),
        frame(0x88, b""),
    ]
    .concat();
    let (mut r, mut back) = (Cursor::new(wire), Vec::new());
    let mut got = Vec::new();
    while let Some(m) = read_message(&mut r, &mut |p| write_frame(&mut back, 0xA, p)).unwrap() {
        got.push(String::from_utf8(m).unwrap());
    }
    assert_eq!(got, ["small", &mid, &big, "分割"]);
    assert_eq!((back[0], back[1]), (0x8A, 0x80 | 2), "the ping is answered, masked");
    let pong: Vec<u8> = back[6..].iter().zip(back[2..6].iter().cycle()).map(|(b, m)| b ^ m).collect();
    assert_eq!(pong, b"hi");
}

#[test]
fn refuses_what_it_cannot_trust() {
    let mut huge = vec![0x81, 127];
    huge.extend(u64::MAX.to_be_bytes());
    let endless = [frame(0x01, &vec![b'x'; 40 << 20]), frame(0x80, &vec![b'x'; 40 << 20])].concat();
    for (name, wire) in [
        ("huge length", huge),
        ("endless fragments", endless),
        ("cut in the middle", vec![0x81, 5, b'a']),
        ("binary", frame(0x82, b"x")),
        ("continuation without a start", frame(0x80, b"x")),
        ("masked by the server", [&[0x81, 0x81][..], &[b'x'; 200]].concat()),
    ] {
        assert!(read_message(&mut Cursor::new(wire), &mut |_| Ok(())).is_err(), "{name}");
    }
}

#[test]
fn handshake_needs_101() {
    let mut sent = Vec::new();
    let ok = b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\nrest";
    let mut r = Cursor::new(ok.to_vec());
    handshake(&mut r, &mut sent).unwrap();
    assert_eq!(&ok[r.position() as usize..], b"rest", "nothing after the header is swallowed");
    assert!(String::from_utf8(sent).unwrap().contains("Upgrade: websocket\r\n"));
    for bad in ["HTTP/1.1 400 Bad Request\r\n\r\n", "", "HTTP/1.1 101 x\r\nhalf"] {
        assert!(handshake(&mut Cursor::new(bad.as_bytes().to_vec()), &mut Vec::new()).is_err(), "{bad}");
    }
}
