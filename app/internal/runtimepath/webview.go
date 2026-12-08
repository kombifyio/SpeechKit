package runtimepath

import "path/filepath"

// WebviewProfileDir is the content-root directory the desktop WebView
// profile uses. An empty Windows WebviewUserDataPath falls back to the
// roaming %APPDATA%\<exe> folder, which a roaming profile would copy.
func WebviewProfileDir() (string, error) {
	root, err := ContentDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "webview"), nil
}
