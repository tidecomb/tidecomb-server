package setup

// The registry: every optional component this build knows how to describe.
//
// Entries live here rather than in setup.go so the mechanism and the list
// of things it operates on stay separable — a feature adding a component
// touches this file and nothing else.
//
// ⚠️ A URL and digest here are load-bearing security state. They are
// pinned in this repo's own source at the same trust level the Dockerfile's
// hand-computed tool digests rely on, and the digest is the only thing
// standing between an operator and whatever the far end actually serves.
// Never add an entry whose SHA-256 was copied from anywhere but the bytes
// themselves, verified against what upstream publishes independently.
var Components = []Component{
	{
		Name: "whisper-base", Kind: KindLocalAsset,

		// Reworded 2026-09-03, when the transcribe API landed and the
		// previous text ("a feature that is not built yet") became false.
		//
		// ⚠️ Still precise about what does and does not exist: the API
		// works, the dashboard action does not. An operator who installs
		// this and then looks for a button will not find one, and telling
		// them so here is cheaper than letting them hunt.
		Enables: "Speech-to-text transcription, muxed into the file as a subtitle " +
			"track. Usable through the API today; there is no dashboard action yet.",

		// MIT, per the model repository's own metadata. OpenAI released
		// the Whisper weights under MIT and ggerganov's ggml conversions
		// carry it forward, which is why this can be offered at all
		// without a licence-acceptance step.
		License:   "MIT",
		SourceURL: "https://huggingface.co/ggerganov/whisper.cpp",

		// The file name whisper.cpp itself uses, so a model installed here
		// is the same file --whisper-model would be pointed at by hand.
		AssetFile: "ggml-base.bin",

		// The exact URL whisper.cpp's own models/download-ggml-model.sh
		// fetches from. Deliberately branch-pinned (resolve/main) rather
		// than commit-pinned: it stays correct for exactly as long as
		// upstream's own installer does, and the digest below — not the
		// URL — is what makes the bytes trustworthy. If upstream ever
		// replaces this file, the install refuses with a checksum error
		// rather than quietly installing something else, which is the
		// failure direction worth having.
		//
		// It redirects to a CDN, which is why Install re-checks the scheme
		// on every hop rather than only the first.
		DownloadURL: "https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-base.bin",

		// Verified two independent ways on 2026-09-03: computed from the
		// downloaded bytes, and matched against the SHA-256 Hugging Face
		// publishes as the file's LFS object id. Both agreed.
		SHA256:    "60ed5bc3dd14eea856493d334349b405782ddcaf0028d4b5df4088345fba2efe",
		SizeBytes: 147951465,
	},
	{
		Name: "whisper-vad", Kind: KindLocalAsset,

		// Added 2026-09-04, alongside the finding that -sns only half-fixes
		// hallucinated captions: it stops the *token text*, but the cue's
		// time span still covers the non-speech gap, so the player shows
		// the previous real caption lingering through music or silence
		// instead of clearing. VAD trims the non-speech audio before
		// whisper ever transcribes it, fixing the span itself.
		//
		// Wired into the pipeline 2026-09-04 (same day): buildArgs() now
		// passes --vad -vm whenever VADModelPath resolves, so installing
		// this from Settings > Setup takes effect on the next transcribe —
		// no server restart, no separate switch. Reworded then, the same
		// way whisper-base's own Enables text was reworded once its API
		// landed — stale "not wired in yet" text is worse than none.
		Enables: "Fixes captions that linger through music or silence instead of " +
			"clearing, by trimming non-speech audio before transcription. " +
			"Takes effect automatically on the next transcribe once installed.",

		// MIT, per the model repository's own metadata (ggml conversions of
		// Silero VAD, itself MIT licensed).
		License:   "MIT",
		SourceURL: "https://huggingface.co/ggml-org/whisper-vad",

		// The file name whisper.cpp's own models/download-vad-model.sh and
		// its vad-speech-segments example both use, and the version its
		// current example invocation picks (v5.1.2 also exists in the same
		// repo, same size, functionally identical in testing — v6.2.0
		// chosen only to follow upstream's own current example, same
		// reasoning whisper-base's URL follows).
		AssetFile: "ggml-silero-v6.2.0.bin",

		// The exact URL whisper.cpp's own models/download-vad-model.sh
		// fetches from. Branch-pinned, not commit-pinned, same tradeoff as
		// whisper-base above: the digest is what makes the bytes
		// trustworthy, not the URL.
		DownloadURL: "https://huggingface.co/ggml-org/whisper-vad/resolve/main/ggml-silero-v6.2.0.bin",

		// Verified two independent ways on 2026-09-04: computed from the
		// downloaded bytes with shasum -a 256, and matched against Hugging
		// Face's own published x-linked-etag for the file. Both agreed.
		SHA256:    "2aa269b785eeb53a82983a20501ddf7c1d9c48e33ab63a41391ac6c9f7fb6987",
		SizeBytes: 885098,
	},
}
