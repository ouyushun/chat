#!/usr/bin/env python3
"""Local Docker Desktop: Chat registration/login -> Server auth -> online delivery.
Creates two explicitly named integration-test accounts; prints no credentials/tokens.
"""
import base64, hashlib, json, os, secrets, socket, struct, subprocess, time, urllib.request, uuid

def nodeport(name, port):
    svc=json.loads(subprocess.check_output(['kubectl','get','svc',name,'-n','openim','-o','json']))
    return next(p['nodePort'] for p in svc['spec']['ports'] if p['port']==port)
CHAT='http://localhost:'+str(nodeport('chat-api-service',10008))
ADMIN='http://localhost:'+str(nodeport('admin-api-service',10009))
SERVER='http://localhost:'+str(nodeport('openim-api-service',10002))
WS_PORT=nodeport('messagegateway-rpc-service',10001)

def api(base,path,data,token=None):
    headers={'Content-Type':'application/json','operationID':'chat-server-it-'+uuid.uuid4().hex}
    if token: headers['token']=token
    req=urllib.request.Request(base+path,json.dumps(data).encode(),headers)
    with urllib.request.urlopen(req,timeout=25) as f: result=json.load(f)
    if result.get('errCode')!=0: raise RuntimeError(path+': '+str(result))
    print('PASS',path,flush=True)
    return result.get('data') or {}

class WebSocket:
    def __init__(self,user):
        self.sock=socket.create_connection(('localhost',WS_PORT),timeout=20)
        self.buf=b''
        info={'token':user['imToken'],'userID':user['userID'],'platformID':5,'operationID':'chat-server-websocket','background':False,'sdkType':'js'}
        v=base64.urlsafe_b64encode(json.dumps(info).encode()).decode().rstrip('=')
        key=base64.b64encode(os.urandom(16)).decode()
        self.sock.sendall(('GET /?v='+v+' HTTP/1.1\r\nHost: localhost:'+str(WS_PORT)+'\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: '+key+'\r\nSec-WebSocket-Version: 13\r\n\r\n').encode())
        while b'\r\n\r\n' not in self.buf: self.buf+=self.sock.recv(4096)
        head,self.buf=self.buf.split(b'\r\n\r\n',1)
        assert b'101 Switching Protocols' in head,head
        print('PASS WebSocket authenticated',user['userID'],flush=True)
    def read(self,n):
        while len(self.buf)<n:
            chunk=self.sock.recv(65536)
            if not chunk: raise EOFError('WebSocket closed')
            self.buf+=chunk
        value,self.buf=self.buf[:n],self.buf[n:]
        return value
    def send(self,opcode,payload):
        mask=os.urandom(4); n=len(payload)
        header=bytes([128|opcode,128|n]) if n<126 else bytes([128|opcode,254])+struct.pack('!H',n)
        self.sock.sendall(header+mask+bytes(b^mask[i%4] for i,b in enumerate(payload)))
    def receive_push(self,marker):
        deadline=time.monotonic()+20
        while time.monotonic()<deadline:
            a,b=self.read(2); n=b&127
            if n==126: n=struct.unpack('!H',self.read(2))[0]
            elif n==127: n=struct.unpack('!Q',self.read(8))[0]
            mask=self.read(4) if b&128 else None
            payload=self.read(n)
            if mask: payload=bytes(v^mask[i%4] for i,v in enumerate(payload))
            op=a&15
            if op==9: self.send(10,payload); continue
            if op==8: raise RuntimeError('Gateway closed connection')
            if op not in (1,2): continue
            msg=json.loads(payload)
            if msg.get('reqIdentifier')==2001:
                data=base64.b64decode(msg['data'])
                if marker.encode() in data:
                    print('PASS online WebSocket message delivery',flush=True)
                    return
        raise TimeoutError('Expected message not received')
    def close(self):
        try: self.send(8,struct.pack('!H',1000))
        finally: self.sock.close()

def main():
    admin=api(ADMIN,'/account/login',{'account':os.getenv('OPENIM_CHAT_ADMIN','chatAdmin'),'password':hashlib.md5(os.getenv('OPENIM_CHAT_ADMIN_PASSWORD','chatAdmin').encode()).hexdigest(),'version':'v1.8.4'})
    users=[]
    suffix=str(int(time.time()))
    for letter in ('a','b'):
        account='chatit'+suffix+letter
        password=hashlib.md5(secrets.token_urlsafe(24).encode()).hexdigest()
        reg=api(CHAT,'/account/register',{'platform':5,'deviceID':'k8s-integration','autoLogin':True,'user':{'email':account+'@example.com','password':password,'nickname':'Chat integration '+letter}},admin['adminToken'])
        assert reg.get('chatToken') and reg.get('imToken'), 'Registration tokens missing'
        login=api(CHAT,'/account/login',{'email':account+'@example.com','password':password,'platform':5,'deviceID':'k8s-integration'})
        assert login['userID']==reg['userID'] and login.get('chatToken') and login.get('imToken')
        api(CHAT,'/user/find/full',{'userIDs':[login['userID']]},login['chatToken'])
        users.append(login)
    api(SERVER,'/user/get_users_info',{'userIDs':[u['userID'] for u in users]},admin['imToken'])
    sockets=[]
    try:
        for user in users: sockets.append(WebSocket(user))
        time.sleep(1)
        for sender,receiver in ((0,1),(1,0)):
            marker='chat-server-integration-'+uuid.uuid4().hex
            api(SERVER,'/msg/send_msg',{'sendID':users[sender]['userID'],'recvID':users[receiver]['userID'],'content':{'content':marker},'contentType':101,'sessionType':1,'senderPlatformID':5},admin['imToken'])
            sockets[receiver].receive_push(marker)
    finally:
        for ws in sockets: ws.close()
    print('INTEGRATION PASSED; test user IDs:',','.join(u['userID'] for u in users),flush=True)

if __name__=='__main__': main()
