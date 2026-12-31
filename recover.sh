#!/bin/bash
# 恢复系统服务配置文件（路径与 deploy.sh 的部署目录 /usr/local/myserver 保持一致）
# 风格与 rmdeploy.sh 对齐：root 检查 + set -euo pipefail + rm -f；
# 预检源文件存在，避免"服务已停止但恢复失败"的半恢复状态

set -euo pipefail

if [ "$EUID" -ne 0 ]; then
    echo "请以 root 权限运行此脚本 (使用 sudo)"
    exit 1
fi

SRC_WS=/usr/local/myserver/webServer/webServer.service
SRC_V5=/usr/local/myserver/v5-result/v5-result.service

# 预检源文件：任一缺失立即退出，此时服务尚未停止，不产生半恢复状态
for f in "$SRC_WS" "$SRC_V5"; do
    if [ ! -f "$f" ]; then
        echo "源文件不存在: $f，中止恢复（请先执行 deploy.sh 部署）"
        exit 1
    fi
done

systemctl stop webServer || true
systemctl stop v5-result || true
systemctl disable webServer || true
systemctl disable v5-result || true
rm -f /usr/lib/systemd/system/webServer.service
rm -f /usr/lib/systemd/system/v5-result.service
cp "$SRC_WS" /usr/lib/systemd/system/webServer.service
cp "$SRC_V5" /usr/lib/systemd/system/v5-result.service
systemctl daemon-reload
systemctl enable webServer
systemctl start webServer
systemctl enable v5-result
systemctl start v5-result
echo "已恢复系统服务配置文件并重新加载";
echo "------------------------------------------------";
# 如需同步更新配置文件，取消以下注释（恢复后需重启服务生效）
# cp server_conf.json /usr/local/myserver/webServer/server_conf.json
# cp v5_conf.json /usr/local/myserver/v5-result/v5_conf.json
# systemctl restart webServer
# systemctl restart v5-result