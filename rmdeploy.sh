#!/bin/bash
# 卸载部署：停止服务并删除 /usr/local/myserver 部署目录（与 deploy.sh 保持一致）
# 高危操作：删除前必须人工确认，防止误删生产数据

set -euo pipefail

if [ "$EUID" -ne 0 ]; then
    echo "请以 root 权限运行此脚本 (使用 sudo)"
    exit 1
fi

echo "即将执行卸载操作："
echo "  - 停止并禁用 webServer / v5-result 服务"
echo "  - 删除系统服务文件 /usr/lib/systemd/system/{webServer,v5-result}.service"
echo "  - 递归删除部署目录 /usr/local/myserver（不可恢复）"
read -r -p "确认删除？(输入 y 继续，其他任意输入取消): " CONFIRM
if [[ "$CONFIRM" != "y" && "$CONFIRM" != "Y" ]]; then
    echo "已取消卸载操作。"
    exit 0
fi

systemctl stop webServer || true
systemctl stop v5-result || true
systemctl disable webServer || true
systemctl disable v5-result || true
rm -f /usr/lib/systemd/system/webServer.service
rm -f /usr/lib/systemd/system/v5-result.service
rm -rf /usr/local/myserver
systemctl daemon-reload
echo "已删除系统服务配置文件并重新加载";
echo "------------------------------------------------";
echo "服务已停止并删除！";