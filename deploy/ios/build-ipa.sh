#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
app="$work/Payload/Shuffle.app"
icons="$work/Assets.xcassets/AppIcon.appiconset"
mkdir -p "$app" "$icons" client/packages
cp deploy/ios/AppIcon.png "$icons/"
cat > "$icons/Contents.json" <<'JSON'
{"images":[{"filename":"AppIcon.png","platform":"ios","idiom":"universal","size":"1024x1024"}],"info":{"version":1,"author":"xcode"}}
JSON
cat > "$app/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleExecutable</key><string>Shuffle</string>
<key>CFBundleIdentifier</key><string>com.chanadu.spotifyshuffler</string>
<key>CFBundleName</key><string>Shuffle</string>
<key>CFBundleDisplayName</key><string>Shuffle</string>
<key>CFBundlePackageType</key><string>APPL</string>
<key>CFBundleInfoDictionaryVersion</key><string>6.0</string>
<key>CFBundleShortVersionString</key><string>1.0</string>
<key>CFBundleVersion</key><string>${GITHUB_RUN_NUMBER:-1}</string>
<key>MinimumOSVersion</key><string>16.0</string>
<key>CFBundleSupportedPlatforms</key><array><string>iPhoneOS</string></array>
<key>UIDeviceFamily</key><array><integer>1</integer></array>
<key>LSRequiresIPhoneOS</key><true/>
<key>UILaunchScreen</key><dict/>
<key>UISupportedInterfaceOrientations</key><array>
<string>UIInterfaceOrientationPortrait</string>
<string>UIInterfaceOrientationLandscapeLeft</string>
<string>UIInterfaceOrientationLandscapeRight</string>
</array>
</dict></plist>
PLIST
xcrun --sdk iphoneos swiftc -parse-as-library -swift-version 5 -O -target arm64-apple-ios16.0 \
  -sdk "$(xcrun --sdk iphoneos --show-sdk-path)" deploy/ios/Shuffle.swift -o "$app/Shuffle"
xcrun --sdk iphoneos actool "$work/Assets.xcassets" --compile "$app" --app-icon AppIcon \
  --platform iphoneos --minimum-deployment-target 16.0 --target-device iphone \
  --product-type com.apple.product-type.application --output-partial-info-plist "$work/icons.plist"
/usr/libexec/PlistBuddy -c "Merge $work/icons.plist" "$app/Info.plist"
plutil -lint "$app/Info.plist"
codesign --force --sign - "$app"
codesign --verify --strict "$app"
xcrun vtool -show-build "$app/Shuffle"
(cd "$work" && zip -qry Shuffle.ipa Payload)
unzip -tq "$work/Shuffle.ipa"
mv "$work/Shuffle.ipa" client/packages/Shuffle.ipa
