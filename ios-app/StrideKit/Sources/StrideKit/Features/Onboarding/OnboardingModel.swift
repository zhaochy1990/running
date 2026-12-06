import Foundation
import Observation

/// Onboarding 单页三步状态机（PR-2 登录域，devops#752/#418/#461 决议；
/// 镜像小程序 `pages/onboarding/onboarding.ts` 与 Flutter 版控制器）。
///
/// 五视图：loading / profile / watch / sync / ready。落点每次进入页面
/// （视图 task）与前台恢复（scenePhase active）时 `refresh()` 重算，所以
/// 续跑是天然的：App 必然会在 24 分钟的同步中途被杀，每次回来都按
/// profile_ready / watch_ready 重新落到该去的那一步。资料齐但完成标记没
/// 写上（上次 complete 失败）会补一次，自愈；完成只发生在资料步
/// （ADR 0013），绑表与同步是可选动作。
@MainActor
@Observable
public final class OnboardingModel {

    public enum Step: Equatable, Sendable {
        case loading, profile, watch, sync, ready
    }

    // ── 落点 ─────────────────────────────────────────────────────────────
    public private(set) var step: Step = .loading

    // ── 资料步（六字段 + 头像，OPTIONS 展示与 VALUES 提交分离）──────────
    public var displayName: String = ""
    public var dob: String?
    public var sex: ProfileSex?
    public var heightText: String = ""
    public var weightText: String = ""
    public var runningAge: RunningAgeRange?
    /// PhotosPicker 选中的头像原图（保存时上传；nil = 未选）。
    public var avatarData: Data?
    public private(set) var saving = false
    public var formError: String?

    // ── 绑表步 ───────────────────────────────────────────────────────────
    public var watchProvider: WatchProvider?
    public var watchEmail: String = ""
    public var watchPassword: String = ""
    public var watchRegion: WatchRegion = .cn
    public private(set) var connecting = false
    public var watchError: String?

    public enum SessionPhase: Equatable, Sendable {
        /// POST 创建中。
        case creating
        case adopting
        /// shell_ready 已确认，正在 profile-only 完成并进首页。
        case entering
        case createFailed
        /// 完成标记写入失败（session 已就绪，只差重走进入）。
        case enterFailed
    }
    public private(set) var sessionPhase: SessionPhase?
    public private(set) var sessionError: String?

    /// 完成引导回调（AppModel：redirect 回跳 / coach 首页）。
    public let onFinish: @MainActor () -> Void

    private let api: APIClient
    private var sessionPollTask: Task<Void, Never>?
    /// session adopting 轮询间隔（Web SESSION_POLL_MS 同款 5s；测试注短）。
    private let sessionPollInterval: Duration

    public init(
        api: APIClient,
        sessionPollInterval: Duration = .seconds(5),
        onFinish: @escaping @MainActor () -> Void
    ) {
        self.api = api
        self.sessionPollInterval = sessionPollInterval
        self.onFinish = onFinish
    }

    // MARK: - 落点重算（唯一的落点决策）

    /// 每次进页面 / 前台恢复都按服务端状态重算该停在哪一步。
    public func refresh() async {
        cancelSessionPoll()
        formError = nil
        watchError = nil
        sessionError = nil
        step = .loading

        let profile: MyProfile
        do {
            profile = try await api.myProfile()
        } catch {
            step = .profile
            formError = "加载失败，请检查网络后重试"
            return
        }

        if !profile.profileReady {
            if profile.displayName?.isEmpty == false { displayName = profile.displayName ?? "" }
            step = .profile
            return
        }
        // 资料齐但完成标记没写上（上次 complete 失败 / 别端没走完）→ 补一次自愈。
        if !profile.completed {
            try? await api.completeOnboarding()
        }
        if !profile.watchReady {
            step = .watch
            return
        }
        guard profile.syncEnabled else {
            step = .ready
            return
        }
        await startSessionSubmit()
    }

    // MARK: - 资料保存（完成只发生在这一步，ADR 0013）

    public func saveProfile() async {
        guard !saving else { return }
        let missing = ProfileFormValidation.missingFields(
            displayName: displayName,
            dob: dob,
            sex: sex,
            heightText: heightText,
            weightText: weightText,
            runningAge: runningAge
        )
        if !missing.isEmpty {
            formError = "还差：\(missing.map(\.rawValue).joined(separator: "、"))"
            return
        }

        saving = true
        formError = nil
        defer { saving = false }

        // 头像可选：上传失败不阻断建档（best-effort，同 markComplete 自愈哲学；
        // 头像是身份装饰，六字段档案才是 canonical 步）。
        if let avatarData {
            if let url = try? await api.uploadAvatar(avatarData) {
                try? await api.updateAvatarURL(url)
            }
        }

        let input = ProfileInput(
            displayName: displayName.trimmingCharacters(in: .whitespaces),
            dob: dob ?? "",
            sex: sex?.rawValue ?? "",
            heightCm: Double(heightText) ?? 0,
            weightKg: Double(weightText) ?? 0,
            runningAgeRange: runningAge?.rawValue ?? ""
        )
        do {
            try await api.postProfile(input)
        } catch let error as ApiError {
            formError = error.statusCode >= 500 ? "服务端异常，请稍后重试" : (error.detail.isEmpty ? "保存失败，请重试" : error.detail)
            return
        } catch {
            formError = "网络异常，请检查网络后重试"
            return
        }
        try? await api.completeOnboarding()
        await refresh()
    }

    // MARK: - 绑表（可跳过）

    public func bindWatch() async {
        guard !connecting else { return }
        guard let provider = watchProvider else {
            watchError = "请先选择手表品牌"
            return
        }
        let email = watchEmail.trimmingCharacters(in: .whitespaces)
        guard !email.isEmpty, !watchPassword.isEmpty else {
            watchError = "请填写账号与密码"
            return
        }

        connecting = true
        watchError = nil
        defer { connecting = false }

        do {
            try await api.watchLogin(provider: provider.rawValue, email: email, password: watchPassword, region: watchRegion.rawValue)
        } catch let error as ApiError {
            watchError = Self.watchErrorMessage(error, provider: provider)
            return
        } catch {
            watchError = "网络异常，请检查网络后重试"
            return
        }
        watchPassword = ""

        await startSessionSubmit()
    }

    /// 「稍后再说，先逛逛」：直接进首页（完成态已由资料步保证）。
    public func skipToHome() {
        onFinish()
    }

    // MARK: - 同步（session 提交，devops#1016）

    private func startSessionSubmit() async {
        step = .sync
        cancelSessionPoll()
        sessionPhase = .creating
        sessionError = nil
        do {
            let view = try await api.createOnboardingSyncSession(retry: false)
            if view.shellReady {
                await enterAppFromSession()
            } else {
                waitForShellReady()
            }
        } catch let error as ApiError {
            if error.statusCode == 403 && error.code == "sync_disabled" {
                step = .ready
                return
            }
            sessionPhase = .createFailed
            sessionError = error.code == "no_watch_provider"
                ? "尚未绑定手表，请返回上一步完成绑定。"
                : "同步任务创建失败，请重试。"
        } catch {
            sessionPhase = .createFailed
            sessionError = "网络错误，同步任务创建失败，请重试。"
        }
    }

    /// 创建失败后的「重试创建」（视图按钮）：重走同一提交链。
    public func retrySessionCreate() async {
        guard sessionPhase == .createFailed else { return }
        await startSessionSubmit()
    }

    /// 只读 GET 轮到 shell_ready（网络抖动继续等；离开页面/前台恢复由
    /// refresh 重算接管）。
    private func waitForShellReady() {
        sessionPhase = .adopting
        sessionPollTask = Task { [weak self] in
            while !Task.isCancelled {
                guard let self else { return }
                if await self.sessionAdoptTick() == false { return }
                try? await Task.sleep(for: self.sessionPollInterval)
            }
        }
    }

    private func sessionAdoptTick() async -> Bool {
        do {
            let view = try await api.onboardingSyncSession()
            if view.shellReady {
                await enterAppFromSession()
                return false
            }
            return true
        } catch {
            // 网络抖动：保留 adopting 状态继续轮询。
            return true
        }
    }

    private func enterAppFromSession() async {
        sessionPhase = .entering
        sessionError = nil
        do {
            try await api.completeOnboarding()
            onFinish()
        } catch {
            sessionPhase = .enterFailed
            sessionError = "无法完成初始化，请检查网络后重试。"
        }
    }

    /// 进入失败的「重试进入」（视图按钮）：只重走完成+进首页，不重建 session。
    public func retryEnterApp() async {
        guard sessionPhase == .enterFailed else { return }
        await enterAppFromSession()
    }

    private func cancelSessionPoll() {
        sessionPollTask?.cancel()
        sessionPollTask = nil
    }

    /// 绑表错误文案（后端把认证/网络错误折叠成 400 防枚举；区域错误提示切换）。
    private static func watchErrorMessage(_ error: ApiError, provider: WatchProvider) -> String {
        let raw = error.detail.isEmpty ? "绑定失败，请重试" : error.detail
        guard error.statusCode == 400 || error.statusCode == 401 else { return raw }
        let lower = raw.lowercased()
        if lower.contains("region") || raw.contains("区域") || raw.contains("地区") {
            return "请切换区域后重试"
        }
        let brand = provider == .garmin ? "Garmin" : "COROS"
        return "邮箱或密码错误，请核对 \(brand) 账号"
    }
}
