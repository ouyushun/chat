# OpenIM Chat Kubernetes 部署

## 前置条件

- 确保已经部署 OpenIM Server 及其依赖组件：
  - Redis
  - MongoDB
  - Kafka
  - MinIO
- 确保 OpenIM Server 对应的 Service 和端口已经暴露。

## 部署 OpenIM Chat

**Chat 依赖 OpenIM Server，因此需要先部署 OpenIM Server。**

进入部署清单目录：

```shell
cd deployments/deploy
```

### 修改 ConfigMap

需要根据实际环境修改 `chat-config.yml` 文件，重点关注以下配置项。

**discovery.yml**

- `kubernetes.namespace`：当前固定为 `openim`，部署清单中的 namespaced 资源也已统一声明为 `openim`。

**mongodb.yml**

- `address`：设置为已经部署的 MongoDB 地址，或者 MongoDB 的 Service 名称和端口。
- `database`：设置为 MongoDB 数据库名称，该数据库需要提前创建。
- `authSource`：设置为用户凭据所在的认证数据库名称，需要提前在该数据库中创建相应用户。

**redis.yml**

- `address`：设置为已经部署的 Redis 地址，或者 Redis 的 Service 名称和端口。

**share.yml**

- `openIM.apiURL`：设置为已经部署的 OpenIM API 地址，也可以使用 `openim-api` 的 Service 名称和端口。
- `openIM.secret`：必须与 OpenIM Server 中 `share.secret` 的值保持一致。

### 配置 Secret

Secret 用于保存密码、密钥等少量敏感数据，其使用方式与 ConfigMap 类似。

#### Redis

将 Redis 密码进行 Base64 编码，然后更新 `redis-secret.yml` 中的 `redis-password`：

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: openim-redis-secret
type: Opaque
data:
  redis-password: b3BlbklNMTIz # 更新为 Redis 密码的 Base64 编码；如果密码为空，可以设置为 ""
```

#### MongoDB

将 MongoDB 用户名和密码进行 Base64 编码，然后更新 `mongo-secret.yml` 中的 `mongo_openim_username` 和 `mongo_openim_password`：

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: openim-mongo-secret
type: Opaque
data:
  mongo_openim_username: b3BlbklN # 更新为 MongoDB 用户名的 Base64 编码；如果用户名为空，可以设置为 ""。该用户需要在 authSource 指定的数据库中创建
  mongo_openim_password: b3BlbklNMTIz # 更新为 MongoDB 密码的 Base64 编码；如果密码为空，可以设置为 ""
```

### 应用 Secret

```shell
kubectl apply -n openim -f redis-secret.yml -f mongo-secret.yml
```

### 应用配置和 Service

部署 ConfigMap 和 Service：

```shell
kubectl apply -n openim -f chat-config.yml -f openim-admin-api-service.yml -f openim-chat-api-service.yml -f openim-admin-rpc-service.yml -f openim-chat-rpc-service.yml
```

### 启动 Chat 服务

创建 Deployment：

```shell
kubectl apply -n openim -f openim-chat-api-deployment.yml -f openim-admin-api-deployment.yml -f openim-chat-rpc-deployment.yml -f openim-admin-rpc-deployment.yml
```

## 验证部署

部署完成后，可以使用以下命令检查资源状态：

```shell
# 查看所有 Pod 的状态
kubectl get pods -n openim

# 查看所有 Service
kubectl get svc -n openim

# 查看所有 Deployment
kubectl get deployments -n openim

# 查看当前命名空间中的主要资源
kubectl get all -n openim
```

## 清理资源

```shell
kubectl delete -n openim -f ./
```

## 注意事项

- 所有 Chat 资源统一部署在 `openim` 命名空间。
