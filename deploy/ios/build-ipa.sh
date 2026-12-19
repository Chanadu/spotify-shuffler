#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
app="$work/Payload/Shuffle.app"
icons="$work/Assets.xcassets/AppIcon.appiconset"
mkdir -p "$app" "$icons" client/packages
sdk="$work/ios-sdk-5.0.1"
curl --fail --location --retry 3 https://codeload.github.com/spotify/ios-sdk/tar.gz/refs/tags/v5.0.1 -o "$work/sdk.tar.gz"
echo "acafc07d35ce3f0bce93cac0031cd1cca1ba7ba6647a3e07e123f2e954ec298b  $work/sdk.tar.gz" | shasum -a 256 -c -
tar -xzf "$work/sdk.tar.gz" -C "$work"
frameworks="$sdk/SpotifyiOS.xcframework/ios-arm64"
cp deploy/ios/AppIcon.png "$icons/"
cat > "$icons/Contents.json" <<'JSON'
{"images":[{"filename":"AppIcon.png","platform":"ios","idiom":"universal","size":"1024x1024"}],"info":{"version":1,"author":"xcode"}}
JSON
cat > "$work/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>Shuffle</string>
<key>CFBundleIdentifier</key><string>com.chanadu.spotifyshuffler</string>
<key>CFBundleURLTypes</key><array><dict>
<key>CFBundleURLName</key><string>com.chanadu.spotifyshuffler</string>
<key>CFBundleURLSchemes</key><array><string>com.chanadu.spotifyshuffler</string></array>
</dict></array>
<key>LSApplicationQueriesSchemes</key><array><string>spotify</string></array>
<key>CFBundleName</key><string>Shuffle</string>
<key>CFBundleDisplayName</key><string>Shuffle</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleInfoDictionaryVersion</key><string>6.0</string>
<key>CFBundleShortVersionString</key><string>1.0</string>
<key>CFBundleVersion</key><string>${GITHUB_RUN_NUMBER:-1}</string>
<key>MinimumOSVersion</key><string>16.0</string>
<key>CFBundleSupportedPlatforms</key><array><string>iPhoneOS</string></array>
<key>LSRequiresIPhoneOS</key><true/>
<key>UILaunchScreen</key><dict/>
<key>UISupportedInterfaceOrientations</key><array>
<string>UIInterfaceOrientationPortrait</string>
<string>UIInterfaceOrientationLandscapeLeft</string>
<string>UIInterfaceOrientationLandscapeRight</string>
</array>
</dict></plist>
PLIST
xcrun --sdk macosx swiftc deploy/ios/ShuffleStatus.swift deploy/ios/tests/main.swift -o "$work/status-tests"
"$work/status-tests"
# Xcode extracts the App Intent and Siri phrases into the app bundle.
cp -R deploy/ios/Shuffle.xcodeproj "$work/"
cp deploy/ios/*.swift "$work/"
ln -s "$frameworks" "$work/Frameworks"
xcodebuild -project "$work/Shuffle.xcodeproj" -target Shuffle -configuration Release \
  -sdk iphoneos ARCHS=arm64 CONFIGURATION_BUILD_DIR="$work/products" build
cp -R "$work/products/Shuffle.app/." "$app/"
test -s "$app/Metadata.appintents/extract.actionsdata"
mkdir -p "$app/Frameworks"
framework="$app/Frameworks/SpotifyiOS.framework"
mkdir -p "$framework"
cp "$frameworks/SpotifyiOS.framework/"{SpotifyiOS,Info.plist,PrivacyInfo.xcprivacy} "$framework/"
cp "$sdk/Licenses/MPMessagePack-LICENSE.md" "$app/"
codesign --force --sign - "$framework"
xcrun --sdk iphoneos actool "$work/Assets.xcassets" --compile "$app" --app-icon AppIcon \
  --platform iphoneos --minimum-deployment-target 16.0 --target-device iphone \
  --product-type com.apple.product-type.application --output-partial-info-plist "$work/icons.plist"
/usr/libexec/PlistBuddy -c "Merge $work/icons.plist" "$app/Info.plist"
plutil -lint "$app/Info.plist"
codesign --force --sign - "$app"
codesign --verify --deep --strict "$app"
xcrun vtool -show-build "$app/Shuffle"
(cd "$work" && zip -qry Shuffle.ipa Payload)
unzip -tq "$work/Shuffle.ipa"
mv "$work/Shuffle.ipa" client/packages/Shuffle.ipa
