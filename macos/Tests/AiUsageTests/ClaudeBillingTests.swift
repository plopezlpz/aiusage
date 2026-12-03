import WebKit
import XCTest
@testable import AiUsage

final class ClaudeBillingTests: XCTestCase {
    let decoder = JSONDecoder()
    func group(_ json: String) throws -> BenefitGroup { try decoder.decode(BillingLedger.self, from: Data(json.utf8)).group() }
    let ledger = #"{"currency":"USD","amount":99999,"tranches":[{"remaining_amount_minor_units":99999}],"promo_tranches":[{"currency":"USD","id":"expired","remaining_amount_minor_units":200,"expires_at":"2020-02-01T00:00:00Z"},{"currency":"USD","id":"a","remaining_amount_minor_units":875,"granted_amount_minor_units":1000,"expires_at":"2030-01-02T00:00:00.000Z","scope":{"kind":"scoped","applies_to":[{"product":"api"}]}}]}"#

    func testPromoOnlyMinorUnitsExpiryAndScope() throws {
        let result = try group(ledger)
        XCTAssertEqual(result.total, 10.75)
        XCTAssertEqual(result.available(at: 1_800_000_000), 8.75)
        XCTAssertEqual(result.grants?.last?.expiresAt, 1_893_542_400)
        XCTAssertTrue(result.grantText(try XCTUnwrap(result.grants?.last)).contains("API only"))
        XCTAssertEqual(try group(#"{"currency":"USD","promo_tranches":[]}"#).total, 0)
        for json in [ledger.replacingOccurrences(of: "USD", with: "EUR"), ledger.replacingOccurrences(of: "875", with: "1001"), ledger.replacingOccurrences(of: "875", with: "-1"), ledger.replacingOccurrences(of: "875", with: "1.25"), ledger.replacingOccurrences(of: "2030-01-02T00:00:00.000Z", with: "bad"), ledger.replacingOccurrences(of: "\"a\"", with: "\"expired\""), #"{"currency":"USD","promo_tranches":null}"#, #"{"currency":"USD"}"#] {
            XCTAssertThrowsError(try group(json))
        }
    }

    func testValidateLargeGrantWithOneCentTranches() {
        let grants = (0...100).map { BenefitGrant(id: String($0), label: "Fixture", amount: $0 == 0 ? 1e10 : 0.01, expiresAt: nil, noExpiry: nil) }
        func row(total: Double) -> DashboardBenefit {
            let group = BenefitGroup(kind: "api_promo", total: total, unlimited: nil, grants: grants, note: nil)
            return DashboardBenefit(id: "promo", provider: "Claude", product: "Platform", group: group, updatedAt: nil, attemptedAt: nil, failure: "", source: "fixture", stale: false)
        }
        XCTAssertNoThrow(try row(total: 1e10 + 1).validate(generatedAt: 1_800_000_000))
        XCTAssertThrowsError(try row(total: 1e10 + 0.99).validate(generatedAt: 1_800_000_000))
    }

    func testFullyAccountedCentsHaveNoPartialExpiryMarker() {
        let grants = [0.30, 0.60].enumerated().map { index, amount in
            BenefitGrant(id: String(index), label: "Fixture", amount: amount, expiresAt: 1_800_000_100, noExpiry: nil)
        }
        let group = BenefitGroup(kind: "api_promo", total: 0.90, unlimited: nil, grants: grants, note: nil)
        XCTAssertEqual(group.missingAmount, 0)
        XCTAssertFalse(group.compactExpiry(at: 1_800_000_000).text.contains("*"))
        XCTAssertEqual(group.available(at: 1_800_000_100), 0)
    }

    func testOnlyMatchingSecureSessionUsedOnPinnedGETs() throws {
        let org = UUID(), now = Date()
        func cookie(_ name: String = "sessionKey", _ domain: String = ".claude.com", _ path: String = "/api/", secure: Bool = true, expires: Date? = nil) throws -> HTTPCookie {
            var props: [HTTPCookiePropertyKey: Any] = [.name: name, .value: "fixture", .domain: domain, .path: path]
            if secure { props[.secure] = "TRUE" }; if let expires { props[.expires] = expires }
            return try XCTUnwrap(HTTPCookie(properties: props))
        }
        let resource = BillingResource.credits(org)
        let req = try resource.request(cookies: [cookie(), cookie("other"), cookie("sessionKey", "claude.com.example.org")], now: now)
        XCTAssertEqual(req.url?.absoluteString, "https://platform.claude.com/api/organizations/\(org.uuidString.lowercased())/prepaid/credits")
        XCTAssertEqual(req.httpMethod, "GET"); XCTAssertEqual(req.value(forHTTPHeaderField: "Cookie"), "sessionKey=fixture")
        let list = BillingResource.organizations
        _ = try list.request(cookies: [cookie("sessionKey", "platform.claude.com", "/api/organizations")], now: now)
        for invalid in [try [cookie(), cookie()], try [cookie("sessionKey", ".claude.ai")], try [cookie("sessionKey", ".claude.com", "/api/org")], try [cookie(secure: false)], try [cookie(expires: now.addingTimeInterval(-120))]] { XCTAssertThrowsError(try list.request(cookies: invalid, now: now)) }
    }

    @MainActor
    func testLegacyConnectionLastGoodAndDisconnect() async throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString), url = dir.appendingPathComponent("cache")
        let suite = UUID().uuidString, defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { try? FileManager.default.removeItem(at: dir); defaults.removePersistentDomain(forName: suite) }
        let second = UUID(); var requests: [URL] = [], fail = false, changes = 0
        defaults.set(second.uuidString, forKey: "ClaudeBilling.selectedOrganization")
        let model = ClaudeBillingConnection(site: .nonPersistent(), defaults: defaults, cacheURL: url, read: { resource, _ in
            requests.append(resource.url)
            switch resource {
            case .organizations: XCTFail("Browser-only sign-in must not enumerate organizations"); return Data()
            case .credits(let id): XCTAssertEqual(id, second); if fail { throw BillingProblem.permission }; return Data(self.ledger.utf8)
            }
        }, changed: { changes += 1 })
        func settle() async throws {
            for _ in 0..<200 where model.busy || model.clearing { try await Task.sleep(nanoseconds: 10_000_000) }
            XCTAssertFalse(model.busy || model.clearing)
        }
        XCTAssertTrue(requests.isEmpty)
        model.refresh(); try await settle(); XCTAssertEqual(model.selected, second); XCTAssertEqual(changes, 1)
        let good = try BillingCache.read(from: url); XCTAssertFalse(good.failed)
        XCTAssertEqual(try FileManager.default.attributesOfItem(atPath: url.path)[.posixPermissions] as? Int, 0o600)
        fail = true; model.refresh(); try await settle()
        let stale = try BillingCache.read(from: url); XCTAssertTrue(stale.failed); XCTAssertEqual(stale.updated, good.updated); XCTAssertEqual(stale.group, good.group)
        model.disconnect(); try await settle(); XCTAssertNil(model.selected); XCTAssertFalse(FileManager.default.fileExists(atPath: url.path))
        model.refresh(); XCTAssertEqual(requests.count, 2)
    }

    @MainActor
    func testDisconnectInvalidatesInflightRefreshEvenIfCacheCannotBeRemoved() async throws {
        let dir = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        let suite = UUID().uuidString, defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { try? FileManager.default.removeItem(at: dir); defaults.removePersistentDomain(forName: suite) }
        defaults.set(UUID().uuidString, forKey: "ClaudeBilling.selectedOrganization")
        var continuation: CheckedContinuation<Data, Never>?, reads = 0
        let model = ClaudeBillingConnection(site: .nonPersistent(), defaults: defaults, cacheURL: dir, read: { _, _ in
            reads += 1; return await withCheckedContinuation { continuation = $0 }
        }, changed: {})
        model.refresh()
        for _ in 0..<100 where continuation == nil { try await Task.sleep(nanoseconds: 10_000_000) }
        let pending = try XCTUnwrap(continuation)
        model.disconnect(); XCTAssertNil(model.selected); XCTAssertNil(defaults.string(forKey: "ClaudeBilling.selectedOrganization"))
        pending.resume(returning: Data(ledger.utf8))
        for _ in 0..<200 where model.clearing { try await Task.sleep(nanoseconds: 10_000_000) }
        XCTAssertTrue(model.message.contains("Could not delete")); XCTAssertNil(model.selected)
        model.refresh(); XCTAssertEqual(reads, 1)
        XCTAssertTrue(try dir.resourceValues(forKeys: [.isDirectoryKey]).isDirectory == true)
    }

    @MainActor
    func testQueuedRefreshStartsBillingOnce() async throws {
        let store = DashboardStore(executable: URL(fileURLWithPath: "/usr/bin/false")); defer { store.stop {} }
        var calls = 0; store.refreshBilling = { calls += 1 }
        store.request(.cache); store.request(.auto); store.request(.force)
        XCTAssertEqual(calls, 0)
        for _ in 0..<200 where store.isRefreshing { try await Task.sleep(nanoseconds: 10_000_000) }
        XCTAssertEqual(calls, 1)
    }
}
