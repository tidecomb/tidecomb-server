// What Apple's own player framework makes of a file, as JSON: used by smoke-web.mjs on a Mac.
import AVFoundation

let asset = AVURLAsset(url: URL(fileURLWithPath: CommandLine.arguments[1]))
let generator = AVAssetImageGenerator(asset: asset)
generator.appliesPreferredTrackTransform = true  // as a player does
let frame = try? await generator.image(at: CMTime(seconds: 1.5, preferredTimescale: 600)).image
let groups = (try? await asset.loadChapterMetadataGroups(bestMatchingPreferredLanguages: ["en"])) ?? []
var chapters: [String] = []
for group in groups {
    for item in group.items where item.commonKey == .commonKeyTitle {
        chapters.append((try? await item.load(.stringValue)) ?? "?")
    }
}
let legible = try? await asset.loadMediaSelectionGroup(for: .legible)
// Each subtitle track is offered twice, the second time as "forced only": that one is not a track of its own.
let subtitles = (legible?.options ?? []).filter { !$0.hasMediaCharacteristic(.containsOnlyForcedSubtitles) }
let result: [String: Any] = ["playable": (try? await asset.load(.isPlayable)) ?? false, "width": frame?.width ?? 0, "height": frame?.height ?? 0,
                             "chapters": chapters, "subtitles": subtitles.count]
print(String(decoding: try JSONSerialization.data(withJSONObject: result), as: UTF8.self))
