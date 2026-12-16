//! Expirations as RFC 3339 times, converted by hand: the crate has no date
//! library.

use std::time::{Duration, SystemTime, UNIX_EPOCH};

/// 9999-12-31T23:59:59.999999Z, the last time RFC 3339 can write, in
/// microseconds since the epoch.
pub(crate) const MAX_MICROS: u64 = 253_402_300_799_999_999;

/// Days since 1970-01-01 of a date in the proleptic Gregorian calendar.
fn days_from_civil(y: i64, m: i64, d: i64) -> i64 {
    let y = if m <= 2 { y - 1 } else { y };
    let era = y.div_euclid(400);
    let yoe = y.rem_euclid(400);
    let mp = (m + 9) % 12;
    let doy = (153 * mp + 2) / 5 + d - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    era * 146_097 + doe - 719_468
}

/// The date of a day since 1970-01-01.
fn civil_from_days(days: i64) -> (i64, i64, i64) {
    let z = days + 719_468;
    let era = z.div_euclid(146_097);
    let doe = z.rem_euclid(146_097);
    let yoe = (doe - doe / 1460 + doe / 36_524 - doe / 146_096) / 365;
    let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
    let mp = (5 * doy + 2) / 153;
    let d = doy - (153 * mp + 2) / 5 + 1;
    let m = if mp < 10 { mp + 3 } else { mp - 9 };
    let y = yoe + era * 400;
    (if m <= 2 { y + 1 } else { y }, m, d)
}

fn days_in_month(y: i64, m: i64) -> i64 {
    match m {
        2 if y % 4 == 0 && (y % 100 != 0 || y % 400 == 0) => 29,
        2 => 28,
        4 | 6 | 9 | 11 => 30,
        _ => 31,
    }
}

/// `t` in RFC 3339, in UTC, exactly: the fraction has no trailing zeros, and
/// a whole second has none. None outside the years 0001 to 9999.
pub(crate) fn format(t: SystemTime) -> Option<String> {
    let nanos: i128 = match t.duration_since(UNIX_EPOCH) {
        Ok(d) => i128::try_from(d.as_nanos()).ok()?,
        Err(e) => -i128::try_from(e.duration().as_nanos()).ok()?,
    };
    let secs = i64::try_from(nanos.div_euclid(1_000_000_000)).ok()?;
    let frac = nanos.rem_euclid(1_000_000_000);
    let (y, m, d) = civil_from_days(secs.div_euclid(86_400));
    if !(1..=9999).contains(&y) {
        return None;
    }
    let s = secs.rem_euclid(86_400);
    let mut out = format!(
        "{y:04}-{m:02}-{d:02}T{:02}:{:02}:{:02}",
        s / 3600,
        s / 60 % 60,
        s % 60
    );
    if frac != 0 {
        out.push('.');
        out.push_str(format!("{frac:09}").trim_end_matches('0'));
    }
    out.push('Z');
    Some(out)
}

/// The microseconds since the epoch of an expiration the server can keep:
/// after the epoch, to the microsecond, and before the year 10000. Anything
/// else is refused rather than rounded.
pub(crate) fn micros(t: SystemTime) -> Result<u64, &'static str> {
    let d = t
        .duration_since(UNIX_EPOCH)
        .ok()
        .filter(|d| !d.is_zero())
        .ok_or("an expiration must be after 1970-01-01T00:00:00Z")?;
    if d.subsec_nanos() % 1000 != 0 {
        return Err("an expiration is kept to the microsecond, and this one has nanoseconds");
    }
    u64::try_from(d.as_micros())
        .ok()
        .filter(|&us| us <= MAX_MICROS)
        .ok_or("an expiration must be before the year 10000")
}

/// Reads an RFC 3339 time: `YYYY-MM-DDTHH:MM:SS`, an optional fraction of 1
/// to 9 digits, and `Z` or an offset `+HH:MM` or `-HH:MM`. Digits past the
/// sixth must be zeros, as an expiration is kept to the microsecond, and the
/// time must be after the epoch and before the year 10000. None for anything
/// else, including a date or a time that doesn't exist.
pub(crate) fn parse(s: &str) -> Option<SystemTime> {
    let b = s.as_bytes();
    let at = |i: usize, c: u8| b.get(i) == Some(&c);
    let num = |i: usize, n: usize| -> Option<i64> {
        let part = b.get(i..i + n)?;
        part.iter()
            .all(u8::is_ascii_digit)
            .then(|| part.iter().fold(0, |a, c| a * 10 + i64::from(c - b'0')))
    };
    if !(at(4, b'-') && at(7, b'-') && at(10, b'T') && at(13, b':') && at(16, b':')) {
        return None;
    }
    let (y, mo, d) = (num(0, 4)?, num(5, 2)?, num(8, 2)?);
    let (h, mi, sec) = (num(11, 2)?, num(14, 2)?, num(17, 2)?);
    let mut i = 19;
    let mut frac = 0;
    if at(i, b'.') {
        let digits = b[i + 1..].iter().take_while(|c| c.is_ascii_digit()).count();
        if !(1..=9).contains(&digits) {
            return None;
        }
        let all = &b[i + 1..i + 1 + digits];
        if all.iter().skip(6).any(|&c| c != b'0') {
            return None;
        }
        for k in 0..6 {
            frac = frac * 10 + all.get(k).map_or(0, |c| i64::from(c - b'0'));
        }
        i += 1 + digits;
    }
    let offset = match &b[i..] {
        b"Z" => 0,
        [sign @ (b'+' | b'-'), _, _, b':', _, _] => {
            let (oh, om) = (num(i + 1, 2)?, num(i + 4, 2)?);
            if oh > 23 || om > 59 {
                return None;
            }
            if *sign == b'-' {
                -(oh * 3600 + om * 60)
            } else {
                oh * 3600 + om * 60
            }
        }
        _ => return None,
    };
    if !(1..=12).contains(&mo) || d < 1 || d > days_in_month(y, mo) || h > 23 || mi > 59 || sec > 59
    {
        return None;
    }
    let secs = days_from_civil(y, mo, d) * 86_400 + h * 3600 + mi * 60 + sec - offset;
    let us = u64::try_from(secs * 1_000_000 + frac)
        .ok()
        .filter(|&us| us > 0 && us <= MAX_MICROS)?;
    Some(UNIX_EPOCH + Duration::from_micros(us))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn at(us: u64) -> SystemTime {
        UNIX_EPOCH + Duration::from_micros(us)
    }

    #[test]
    fn civil_dates_round_trip() {
        // Every day from 1600 to 2500, through leap years and centuries.
        let first = days_from_civil(1600, 1, 1);
        let mut expect = (1600, 1, 1);
        for day in first..days_from_civil(2500, 1, 1) {
            assert_eq!(civil_from_days(day), expect, "day {day}");
            assert_eq!(
                days_from_civil(expect.0, expect.1, expect.2),
                day,
                "{expect:?}"
            );
            let (y, m, d) = expect;
            expect = if d < days_in_month(y, m) {
                (y, m, d + 1)
            } else if m < 12 {
                (y, m + 1, 1)
            } else {
                (y + 1, 1, 1)
            };
        }
        assert_eq!(days_from_civil(1970, 1, 1), 0);
        assert_eq!(days_from_civil(2000, 3, 1), 11_017);
        assert_eq!(days_from_civil(1, 1, 1), -719_162);
        assert_eq!(days_from_civil(9999, 12, 31), 2_932_896);
    }

    #[test]
    fn formats() {
        for (us, want) in [
            (1, "1970-01-01T00:00:00.000001Z"),
            (4_102_444_800_123_456, "2100-01-01T00:00:00.123456Z"),
            (4_136_846_706_700_000, "2101-02-03T04:05:06.7Z"),
            (4_115_536_200_000_000, "2100-06-01T12:30:00Z"),
            (951_782_400_000_000, "2000-02-29T00:00:00Z"),
            (MAX_MICROS, "9999-12-31T23:59:59.999999Z"),
        ] {
            assert_eq!(format(at(us)).as_deref(), Some(want));
            assert_eq!(parse(want), Some(at(us)), "{want}");
            assert_eq!(micros(at(us)), Ok(us), "{want}");
        }
        // Exactly, also where a write would refuse the time.
        assert_eq!(
            format(UNIX_EPOCH - Duration::from_nanos(1)).as_deref(),
            Some("1969-12-31T23:59:59.999999999Z")
        );
        assert_eq!(
            format(UNIX_EPOCH + Duration::new(1, 5)).as_deref(),
            Some("1970-01-01T00:00:01.000000005Z")
        );
        assert_eq!(format(at(MAX_MICROS + 1)), None);
    }

    #[test]
    fn refuses_what_the_server_cant_keep() {
        assert!(micros(UNIX_EPOCH).is_err());
        assert!(micros(UNIX_EPOCH - Duration::from_secs(1)).is_err());
        assert!(micros(UNIX_EPOCH + Duration::new(1, 1)).is_err());
        assert!(micros(at(MAX_MICROS + 1)).is_err());
    }

    #[test]
    fn parses_offsets_and_zeros() {
        let t = at(4_102_444_800_123_456);
        for s in [
            "2100-01-01T00:00:00.123456Z",
            "2100-01-01T00:00:00.123456000Z",
            "2100-01-01T01:30:00.123456+01:30",
            "2099-12-31T23:00:00.123456-01:00",
        ] {
            assert_eq!(parse(s), Some(t), "{s}");
        }
        assert_eq!(
            parse("2100-01-01T00:00:00.100Z"),
            Some(at(4_102_444_800_100_000))
        );
    }

    #[test]
    fn refuses_malformed_times() {
        for s in [
            "",
            "2100-01-01",
            "2100-01-01T00:00:00",
            "2100-01-01t00:00:00Z",
            "2100-01-01T00:00:00z",
            "2100-01-01 00:00:00Z",
            "2100-01-01T00:00:00.Z",
            "2100-01-01T00:00:00.1234567891Z",
            "2100-01-01T00:00:00.123456789Z",
            "2100-01-01T00:00:00.0000001Z",
            "2100-01-01T00:00:60Z",
            "2100-02-29T00:00:00Z",
            "2101-02-30T00:00:00Z",
            "2100-13-01T00:00:00Z",
            "2100-00-01T00:00:00Z",
            "2100-01-00T00:00:00Z",
            "2100-01-01T24:00:00Z",
            "2100-01-01T00:60:00Z",
            "2100-01-01T00:00:00+24:00",
            "2100-01-01T00:00:00+01:60",
            "2100-01-01T00:00:00+0100",
            "2100-01-01T00:00:00Z ",
            "+100-01-01T00:00:00Z",
            "1970-01-01T00:00:00Z",
            "1969-12-31T23:59:59Z",
            "1970-01-01T01:00:00+01:00",
            "9999-12-31T23:59:59-01:00",
            "2100-01-01T00:00:00.12345\u{0661}Z",
        ] {
            assert_eq!(parse(s), None, "{s}");
        }
    }
}
