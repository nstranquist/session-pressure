import Foundation

public enum PressureJSON {
    public static let decoder: JSONDecoder = {
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .custom { decoder in
            let container = try decoder.singleValueContainer()
            if let seconds = try? container.decode(Double.self) {
                return Date(timeIntervalSince1970: seconds)
            }
            let string = try container.decode(String.self)
            if let date = parseISO8601(string) {
                return date
            }
            throw DecodingError.dataCorruptedError(
                in: container,
                debugDescription: "Unrecognized date: \(string)"
            )
        }
        return decoder
    }()

    private enum FastParseResult {
        case parsed(Date)
        case invalid
        case unrecognized
    }

    /// Zero-allocation fast path for RFC 3339 timestamps emitted by the Go CLI,
    /// with thread-local cached Foundation formatters as a fallback.
    public static func parseISO8601(_ string: String) -> Date? {
        switch parseRFC3339Fast(string) {
        case .parsed(let date): return date
        case .invalid: return nil
        case .unrecognized: return parseISO8601Fallback(string)
        }
    }

    private static func parseRFC3339Fast(_ string: String) -> FastParseResult {
        let bytes = Array(string.utf8)
        let n = bytes.count
        // Minimum valid RFC 3339: "YYYY-MM-DDTHH:MM:SSZ" (20 bytes)
        guard n >= 20 else { return .unrecognized }
        guard bytes[4] == 0x2D, bytes[7] == 0x2D, // '-'
              bytes[10] == 0x54 || bytes[10] == 0x74 || bytes[10] == 0x20, // 'T', 't', ' '
              bytes[13] == 0x3A, bytes[16] == 0x3A else { return .unrecognized } // ':'

        func digit(_ i: Int) -> Int? {
            let b = bytes[i]
            guard b >= 0x30, b <= 0x39 else { return nil }
            return Int(b - 0x30)
        }
        func twoDigits(_ i: Int) -> Int? {
            guard let a = digit(i), let b = digit(i + 1) else { return nil }
            return a * 10 + b
        }
        func fourDigits(_ i: Int) -> Int? {
            guard let a = twoDigits(i), let b = twoDigits(i + 2) else { return nil }
            return a * 100 + b
        }

        guard let year = fourDigits(0),
              let month = twoDigits(5),
              let day = twoDigits(8),
              let hour = twoDigits(11),
              let minute = twoDigits(14),
              let second = twoDigits(17) else {
            return .unrecognized
        }
        guard (1...12).contains(month),
              (1...daysInMonth(year: year, month: month)).contains(day),
              (0...23).contains(hour),
              (0...59).contains(minute) else {
            return .invalid
        }
        // Leap seconds (second == 60) delegate to Foundation fallback.
        if second == 60 { return .unrecognized }
        guard (0...59).contains(second) else { return .invalid }

        var idx = 19
        var nanos: Int64 = 0
        if idx < n, bytes[idx] == 0x2E { // '.'
            idx += 1
            let fracStart = idx
            var scale: Int64 = 100_000_000
            while idx < n, let d = digit(idx) {
                if scale > 0 {
                    nanos += Int64(d) * scale
                    scale /= 10
                }
                idx += 1
            }
            guard idx > fracStart else { return .invalid }
        }

        guard idx < n else { return .unrecognized }
        let tzOffsetSeconds: Int64
        let tzChar = bytes[idx]
        if tzChar == 0x5A || tzChar == 0x7A { // 'Z' or 'z'
            idx += 1
            tzOffsetSeconds = 0
        } else if tzChar == 0x2B || tzChar == 0x2D { // '+' or '-'
            let sign: Int64 = tzChar == 0x2B ? 1 : -1
            idx += 1
            guard idx + 2 <= n, let tzHour = twoDigits(idx), (0...23).contains(tzHour) else { return .invalid }
            idx += 2
            if idx < n, bytes[idx] == 0x3A { idx += 1 }
            guard idx + 2 <= n, let tzMinute = twoDigits(idx), (0...59).contains(tzMinute) else { return .invalid }
            idx += 2
            tzOffsetSeconds = sign * Int64(tzHour * 3600 + tzMinute * 60)
        } else {
            return .unrecognized
        }
        guard idx == n else { return .unrecognized }

        let days = daysFromCivil(year: Int64(year), month: Int64(month), day: Int64(day))
        let totalSeconds = days * 86_400 + Int64(hour * 3600 + minute * 60 + second) - tzOffsetSeconds
        return .parsed(Date(timeIntervalSince1970: Double(totalSeconds) + Double(nanos) / 1_000_000_000.0))
    }

    private static func daysInMonth(year: Int, month: Int) -> Int {
        switch month {
        case 1, 3, 5, 7, 8, 10, 12: return 31
        case 4, 6, 9, 11: return 30
        case 2:
            let leap = (year % 4 == 0 && year % 100 != 0) || (year % 400 == 0)
            return leap ? 29 : 28
        default: return 0
        }
    }

    private static func daysFromCivil(year: Int64, month: Int64, day: Int64) -> Int64 {
        let yr = month <= 2 ? year - 1 : year
        let era = (yr >= 0 ? yr : yr - 399) / 400
        let yoe = yr - era * 400
        let doy = (153 * (month + (month > 2 ? -3 : 9)) + 2) / 5 + day - 1
        let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy
        return era * 146_097 + doe - 719_468
    }

    private static func parseISO8601Fallback(_ string: String) -> Date? {
        let dict = Thread.current.threadDictionary
        let fractional: ISO8601DateFormatter
        if let cached = dict["NDevPressure.ISO8601.fractional"] as? ISO8601DateFormatter {
            fractional = cached
        } else {
            let f = ISO8601DateFormatter()
            f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
            dict["NDevPressure.ISO8601.fractional"] = f
            fractional = f
        }
        if let date = fractional.date(from: string) {
            return date
        }
        let basic: ISO8601DateFormatter
        if let cached = dict["NDevPressure.ISO8601.basic"] as? ISO8601DateFormatter {
            basic = cached
        } else {
            let f = ISO8601DateFormatter()
            f.formatOptions = [.withInternetDateTime]
            dict["NDevPressure.ISO8601.basic"] = f
            basic = f
        }
        if let date = basic.date(from: string) {
            return date
        }
        let loose: DateFormatter
        if let cached = dict["NDevPressure.ISO8601.loose"] as? DateFormatter {
            loose = cached
        } else {
            let f = DateFormatter()
            f.locale = Locale(identifier: "en_US_POSIX")
            f.timeZone = TimeZone(secondsFromGMT: 0)
            f.dateFormat = "yyyy-MM-dd'T'HH:mm:ss.SSSSSSZ"
            dict["NDevPressure.ISO8601.loose"] = f
            loose = f
        }
        let normalized = normalizeFractional(string.replacingOccurrences(of: "Z", with: "+0000"))
        return loose.date(from: normalized)
    }

    private static func normalizeFractional(_ value: String) -> String {
        guard let dot = value.firstIndex(of: ".") else { return value }
        let head = value[..<dot]
        let tail = value[value.index(after: dot)...]
        var digits = ""
        var suffix = ""
        for ch in tail {
            if ch.isNumber {
                if digits.count < 6 { digits.append(ch) }
            } else {
                suffix = String(tail[tail.firstIndex(of: ch)!...])
                break
            }
        }
        while digits.count < 6 { digits.append("0") }
        return "\(head).\(digits)\(suffix)"
    }

    public static func decode<T: Decodable>(_ type: T.Type, from data: Data) throws -> T {
        try decoder.decode(type, from: data)
    }
}
