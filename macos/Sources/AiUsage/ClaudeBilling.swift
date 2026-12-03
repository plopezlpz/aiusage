import Foundation
import WebKit

// Console credentials stay in AI Usage's own WebKit store. No system browser,
// API key, Claude Code credential, purchase, redemption or claim is involved.
struct BillingOrg: Decodable, Identifiable {
    let uuid: UUID
    let name: String
    let capabilities: [String]?
    var id: UUID { uuid }
}

enum BillingProblem: String, LocalizedError {
    case login = "The old in-app session is unavailable. Open Billing in your browser to view your credits."
    case permission = "This account cannot view billing for the selected organization."
    case invalid = "Claude Console returned unsupported billing data."
    case offline = "Claude Console could not be reached. Try refreshing."
    case storage = "Could not update the local billing cache."
    var errorDescription: String? { rawValue }
}

struct BillingLedger: Decodable {
    struct Tranche: Decodable {
        let id: String?
        let currency: String
        let remaining_amount_minor_units: Int64
        let granted_amount_minor_units: Int64?
        let expires_at: String?
        let scope: Scope?
        struct Scope: Decodable {
            let kind: String
            let applies_to: [Product]?
            struct Product: Decodable { let product: String }
        }
    }
    let currency: String
    let promo_tranches: [Tranche] // A missing list is unknown, never a zero balance.

    func group() throws -> BenefitGroup {
        guard currency == "USD", promo_tranches.count <= 1000 else { throw BillingProblem.invalid }
        let iso = ISO8601DateFormatter(), fractional = ISO8601DateFormatter()
        fractional.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        var cents: Int64 = 0, grants: [BenefitGrant] = [], ids = Set<String>()
        for (index, grant) in promo_tranches.enumerated() {
            let amount = grant.remaining_amount_minor_units
            guard grant.currency == "USD", amount <= (grant.granted_amount_minor_units ?? amount), (0...100_000_000_000_000 - cents).contains(amount) else { throw BillingProblem.invalid }
            var expiration: Int64?
            if let text = grant.expires_at {
                guard let date = fractional.date(from: text) ?? iso.date(from: text), (1577836800...7258118400).contains(date.timeIntervalSince1970) else { throw BillingProblem.invalid }
                expiration = Int64(date.timeIntervalSince1970)
            }
            if let id = grant.id, !ids.insert(id).inserted { throw BillingProblem.invalid }
            guard amount > 0 else { continue }
            let label: String
            if grant.scope?.kind == "scoped" {
                let products = (grant.scope?.applies_to ?? []).map(\.product)
                label = products == ["api"] ? "API only" : products.isEmpty ? "Scoped promotional credit" : "Scoped: " + products.joined(separator: ", ")
            } else { label = "Promotional credit" }
            guard label.utf8.count <= 128, label.unicodeScalars.allSatisfy({ $0.isASCII && $0.value >= 32 && $0.value < 127 }) else { throw BillingProblem.invalid }
            cents += amount
            grants.append(BenefitGrant(id: "promo-\(index)", label: label, amount: Double(amount)/100, expiresAt: expiration, noExpiry: nil))
        }
        return BenefitGroup(kind: "api_promo", total: Double(cents)/100, unlimited: nil, grants: grants, note: "Promotional USD credits only, for the selected Claude Console organization. Purchased balances and unclaimed offers are excluded.")
    }
}

struct BillingCache: Codable {
    let updated: Int64
    var attempted: Int64
    var failed: Bool
    let group: BenefitGroup

    static var url: URL { FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask)[0].appendingPathComponent("aiusage/claude-platform.json") }
    static func read(from url: URL) throws -> Self {
        let attributes = try url.resourceValues(forKeys: [.isRegularFileKey, .isSymbolicLinkKey])
        guard attributes.isRegularFile == true && attributes.isSymbolicLink != true else { throw BillingProblem.storage }
        let handle = try FileHandle(forReadingFrom: url)
        defer { try? handle.close() }
        guard let data = try handle.read(upToCount: 1_048_577), data.count <= 1_048_576 else { throw BillingProblem.storage }
        return try JSONDecoder().decode(Self.self, from: data)
    }

    func save(to url: URL) throws {
        do { try write(to: url) } catch { throw BillingProblem.storage }
    }

    private func write(to url: URL) throws {
        let parent = url.deletingLastPathComponent()
        try FileManager.default.createDirectory(at: parent, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let temporary = parent.appendingPathComponent(".billing-" + UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: temporary) }
        let bytes = try JSONEncoder().encode(self)
        guard FileManager.default.createFile(atPath: temporary.path, contents: bytes, attributes: [.posixPermissions: 0o600]), rename(temporary.path, url.path) == 0 else { throw BillingProblem.storage }
    }
}

private final class NoBillingRedirects: NSObject, URLSessionTaskDelegate {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse, newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) { completionHandler(nil) }
}

enum BillingResource {
    case organizations, credits(UUID)
    var url: URL {
        let origin = URL(string: "https://platform.claude.com/api/organizations")!
        switch self {
        case .organizations: return origin
        case .credits(let org): return origin.appendingPathComponent(org.uuidString.lowercased()).appendingPathComponent("prepaid/credits")
        }
    }

    func request(cookies available: [HTTPCookie], now: Date) throws -> URLRequest {
        let endpoint = url
        let cookies = available.filter {
            let domain = $0.domain.lowercased()
            return $0.name == "sessionKey" && $0.isSecure && ["platform.claude.com", ".platform.claude.com", ".claude.com"].contains(domain) && (endpoint.path == $0.path || endpoint.path.hasPrefix($0.path.hasSuffix("/") ? $0.path : $0.path + "/")) && ($0.expiresDate ?? .distantFuture) > now
        }
        guard cookies.count == 1 else { throw BillingProblem.login }
        var req = URLRequest(url: endpoint)
        req.allHTTPHeaderFields = HTTPCookie.requestHeaderFields(with: cookies)
        req.setValue("application/json", forHTTPHeaderField: "Accept")
        return req
    }

    @MainActor func read(from store: WKWebsiteDataStore) async throws -> Data {
        let endpoint = url
        let req = try request(cookies: await store.httpCookieStore.allCookies(), now: Date())
        let config = URLSessionConfiguration.ephemeral
        config.httpShouldSetCookies = false; config.httpCookieStorage = nil; config.urlCache = nil; config.urlCredentialStorage = nil
        config.timeoutIntervalForRequest = 12; config.timeoutIntervalForResource = 20
        let session = URLSession(configuration: config, delegate: NoBillingRedirects(), delegateQueue: nil)
        defer { session.invalidateAndCancel() }
        let (bytes, response) = try await session.bytes(for: req)
        guard let http = response as? HTTPURLResponse, http.url == endpoint else { throw BillingProblem.invalid }
        switch http.statusCode {
        case 200: break
        case 401, 300..<400: throw BillingProblem.login
        case 403: throw BillingProblem.permission
        default: throw BillingProblem.offline
        }
        guard http.mimeType == "application/json", http.expectedContentLength <= 1_048_576 else { throw BillingProblem.invalid }
        var data = Data()
        for try await byte in bytes {
            guard data.count < 1_048_576 else { throw BillingProblem.invalid }
            data.append(byte)
        }
        return data
    }
}
