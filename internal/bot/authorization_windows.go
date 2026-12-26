package bot

import (
	"os"
	"path/filepath"
)

// System Windows PowerShell and WinForms are present on Windows desktops.
// Only PNG bytes cross stdin. No dynamic script, URL argument, temp file,
// browser history, localhost HTTP endpoint or online QR service is needed.
const qrWindow = `
$ErrorActionPreference='Stop'
Add-Type -AssemblyName System.Windows.Forms
Add-Type -AssemblyName System.Drawing
if (![Environment]::UserInteractive) {exit 1}
[System.Windows.Forms.Application]::EnableVisualStyles()
$bytes=[Convert]::FromBase64String([Console]::In.ReadToEnd())
$ms=[IO.MemoryStream]::new($bytes)
$picture=[Drawing.Bitmap]::new($ms)
$form=[Windows.Forms.Form]::new()
$raise=[Windows.Forms.Timer]::new()
try {
    $form.Text='企微机器人 · 权限确认'
    $form.StartPosition='CenterScreen'
    $form.FormBorderStyle='FixedDialog'
    $form.MaximizeBox=$false
    $form.BackColor=[Drawing.Color]::White
    $width=[Math]::Max(440,$picture.Width+32)
    $form.ClientSize=[Drawing.Size]::new($width,($picture.Height+142))
    $title=[Windows.Forms.Label]::new()
    $title.Text='请用企业微信扫一扫'
    $title.Font=[Drawing.Font]::new('Microsoft YaHei UI',15,[Drawing.FontStyle]::Bold)
    $title.TextAlign='MiddleCenter'
    $title.SetBounds(0,0,$width,58)
    $pic=[Windows.Forms.PictureBox]::new()
    $pic.Image=$picture
    $pic.SizeMode='CenterImage'
    $pic.SetBounds(0,58,$width,$picture.Height)
    $note=[Windows.Forms.Label]::new()
    $note.Text="核对机器人名称和权限后再确认。"+[Environment]::NewLine+"完成后请关闭窗口，原操作不会自动重试。"
    $note.Font=[Drawing.Font]::new('Microsoft YaHei UI',10)
    $note.TextAlign='MiddleCenter'
    $note.SetBounds(0,(58+$picture.Height),$width,76)
    $form.Controls.AddRange(@($title,$pic,$note))
    $raise.Interval=3000
    $raise.Add_Tick({$form.TopMost=$false; $raise.Stop()})
    $form.Add_Shown({
        # The guarded process inherits SW_HIDE for its first ShowWindow.
        # Explicitly show the form again without exposing a console window.
        $form.Hide()
        $form.TopMost=$true
        $form.Show()
        $form.Activate()
        $form.Refresh()
        if (!$form.Visible) { $form.Close(); return }
        $raise.Start()
        [Console]::Out.WriteLine('READY')
        [Console]::Out.Flush()
    })
    [Windows.Forms.Application]::Run($form)
} finally {
    $raise.Dispose()
    $form.Dispose()
    $picture.Dispose()
    $ms.Dispose()
}
`

func authorizationDialog() (string, []string) {
	shell := filepath.Join(os.Getenv("SystemRoot"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	if !filepath.IsAbs(shell) {
		return "", nil
	}
	return shell, []string{"-NoProfile", "-NonInteractive", "-STA", "-Command", qrWindow}
}
