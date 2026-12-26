package bot

// macOS ships osascript and AppKit. Feed only PNG bytes over the guarded
// process's stdin. Do not create a QR file or put the grant URL in argv.
const qrWindow = `
ObjC.import("AppKit")
function run() {
    const app = $.NSApplication.sharedApplication
    app.setActivationPolicy($.NSApplicationActivationPolicyAccessory)
    const data = $.NSFileHandle.fileHandleWithStandardInput.readDataToEndOfFile
    const png = $.NSData.alloc.initWithBase64EncodedDataOptions(data, 0)
    const image = $.NSImage.alloc.initWithData(png)
    if (!image || !image.isValid) throw new Error("Invalid QR image")
    const view = $.NSImageView.alloc.initWithFrame($.NSMakeRect(0, 0, image.size.width, image.size.height))
    view.image = image
    view.imageScaling = $.NSImageScaleNone
    const alert = $.NSAlert.alloc.init
    alert.messageText = "请用企业微信扫一扫"
    alert.informativeText = "核对机器人名称和权限后再确认。完成后请关闭窗口，原操作不会自动重试。"
    alert.accessoryView = view
    alert.addButtonWithTitle("关闭")
    alert.layout
    app.activateIgnoringOtherApps(true)
    alert.window.center
    alert.window.makeKeyAndOrderFront(null)
    alert.window.displayIfNeeded
    if (!alert.window.isVisible) throw new Error("Window unavailable")
    $.NSFileHandle.fileHandleWithStandardOutput.writeData($("READY\n").dataUsingEncoding($.NSUTF8StringEncoding))
    alert.runModal
}
`

func authorizationDialog() (string, []string) {
	return "/usr/bin/osascript", []string{"-l", "JavaScript", "-e", qrWindow}
}
