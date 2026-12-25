// swift-tools-version: 6.0
import PackageDescription

// llama.cpp's own iOS XCFramework, for the LLMTUIiOSGGUF comparison target
// only. Same release as the Go runtime's pin. SwiftPM refuses the archive if
// its SHA-256 differs. To move the pin, see "Change a runtime pin" in
// Documentation/iOS-Architecture.md. Never go below b11556: earlier builds
// load the Bonsai Q2_0 file but lack its Hadamard transform.
let package = Package(
    name: "LlamaRuntime",
    platforms: [.iOS(.v18)],
    products: [.library(name: "LlamaRuntime", targets: ["llama"])],
    targets: [
        .binaryTarget(
            name: "llama",
            url: "https://github.com/ggml-org/llama.cpp/releases/download/b13368/llama-b13368-xcframework.zip",
            checksum: "00ecc2c07b9f3c8fbbc428015e11757b431eec126ef8761b5f67dc18fa40fef6"
        )
    ]
)
