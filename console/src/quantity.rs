use k8s_openapi::apimachinery::pkg::api::resource::Quantity;

const BINARY: [(&str, u32); 6] = [
    ("Ki", 10),
    ("Mi", 20),
    ("Gi", 30),
    ("Ti", 40),
    ("Pi", 50),
    ("Ei", 60),
];

fn scale(suffix: &str) -> Option<(i128, i128)> {
    if let Some((_, bits)) = BINARY.iter().find(|(s, _)| *s == suffix) {
        return Some((1i128 << bits, 1));
    }
    let exp: i32 = match suffix {
        "" => 0,
        "n" => -9,
        "u" => -6,
        "m" => -3,
        "k" => 3,
        "M" => 6,
        "G" => 9,
        "T" => 12,
        "P" => 15,
        "E" => 18,
        s => s.strip_prefix(['e', 'E'])?.parse().ok()?,
    };
    if !(-18..=18).contains(&exp) {
        return None;
    }
    let p = 10i128.checked_pow(exp.unsigned_abs())?;
    Some(if exp >= 0 { (p, 1) } else { (1, p) })
}

pub fn parse_milli(raw: &str) -> Option<i128> {
    let (negative, s) = match raw.as_bytes().first()? {
        b'-' => (true, &raw[1..]),
        b'+' => (false, &raw[1..]),
        _ => (false, raw),
    };
    let end = s
        .find(|c: char| !c.is_ascii_digit() && c != '.')
        .unwrap_or(s.len());
    let (number, suffix) = s.split_at(end);
    let (int, frac) = number.split_once('.').unwrap_or((number, ""));
    if (int.is_empty() && frac.is_empty()) || frac.contains('.') || int.len() + frac.len() > 30 {
        return None;
    }
    let digits: i128 = format!("0{int}{frac}").parse().ok()?;
    let (mul, div) = scale(suffix)?;
    let den = div.checked_mul(10i128.checked_pow(u32::try_from(frac.len()).ok()?)?)?;
    let num = digits.checked_mul(mul)?.checked_mul(1000)?;
    let value = num.checked_add(den - 1)? / den;
    Some(if negative { -value } else { value })
}

pub fn milli(q: &Quantity) -> Option<i128> {
    parse_milli(&q.0)
}

pub fn format_count(milli: i128) -> String {
    if milli % 1000 == 0 {
        (milli / 1000).to_string()
    } else {
        format!("{milli}m")
    }
}

pub fn format_bytes(milli: i128) -> String {
    if milli != 0 && milli % 1000 == 0 {
        let v = milli / 1000;
        for (suffix, bits) in BINARY.iter().rev() {
            if v % (1i128 << bits) == 0 {
                return format!("{}{suffix}", v >> bits);
            }
        }
    }
    format_count(milli)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_and_formats() {
        for (raw, want) in [
            ("1", 1000),
            ("500m", 500),
            ("1.5", 1500),
            (".5", 500),
            ("2Gi", 2i128 * (1 << 30) * 1000),
            ("1.5Ki", 1_536_000),
            ("1G", 1_000_000_000_000),
            ("2e3", 2_000_000),
            ("1n", 1),
            ("-1", -1000),
            ("0", 0),
        ] {
            assert_eq!(parse_milli(raw), Some(want), "{raw}");
        }
        for bad in ["", "x", "1x", "1.2.3", "Gi", "1e99"] {
            assert_eq!(parse_milli(bad), None, "{bad}");
        }
        assert_eq!(format_count(1500), "1500m");
        assert_eq!(format_count(4000), "4");
        assert_eq!(format_bytes(20 * (1 << 30) * 1000), "20Gi");
        assert_eq!(format_bytes(0), "0");
    }
}
