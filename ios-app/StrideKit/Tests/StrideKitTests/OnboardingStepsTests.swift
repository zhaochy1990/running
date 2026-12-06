import Foundation
import Testing
@testable import StrideKit

@Suite struct OnboardingStepsTests {

    @Test func optionValuesSeparateFromLabels() {
        // VALUES 是提交 token（Go oneof），OPTIONS 只是中文标签
        #expect(ProfileSex.allCases.map(\.rawValue) == ["male", "female", "other"])
        #expect(ProfileSex.female.label == "女")
        #expect(RunningAgeRange.allCases.map(\.rawValue) == ["unknown", "lt_6m", "6m_1y", "1y_3y", "3y_plus"])
        #expect(RunningAgeRange.lt6m.label == "不足 6 个月")
        #expect(RunningAgeRange.y3Plus.label == "3 年以上")
        #expect(WatchRegion.global.rawValue == "global")
        #expect(WatchRegion.cn.label == "中国区")
    }

    @Test func validationListsMissingFields() {
        let missing = ProfileFormValidation.missingFields(
            displayName: "  ", dob: nil, sex: nil,
            heightText: "abc", weightText: "-3", runningAge: nil
        )
        #expect(missing.map(\.rawValue) == ["昵称", "生日", "性别", "身高", "体重", "跑步年限"])

        let none = ProfileFormValidation.missingFields(
            displayName: "跑者", dob: "1990-01-01", sex: .male,
            heightText: "178", weightText: "70", runningAge: .unknown
        )
        #expect(none.isEmpty)
    }
}
