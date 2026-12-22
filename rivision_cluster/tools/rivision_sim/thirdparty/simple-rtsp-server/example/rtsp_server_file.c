#include "rtsp_server_handle.h"
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#define SERVER_IP   "0.0.0.0"
#define DEFAULT_PORT 8554
#define USER        "admin"
#define PASSWORD    "123456"

int main(int argc, char *argv[])
{
#ifdef RTSP_FILE_SERVER
    if(argc < 3){
        printf("./rtsp_server_file auth loop dir_path [port]\n");
        printf("  auth: 0=no auth, 1=auth (admin:123456)\n");
        printf("  loop: 0=once, 1=loop\n");
        printf("  dir_path: video directory (default: ../mp4path)\n");
        printf("  port: RTSP port (default: 8554)\n");
        return -1;
    }
    int auth = atoi(argv[1]);
    int file_reloop_flag = atoi(argv[2]);
    const char *default_path = "../mp4path";
    char *dir_path = NULL;
    int server_port = DEFAULT_PORT;
    if(argc > 3){
        dir_path = argv[3];
    }
    else{
        dir_path = (char *)default_path;
    }
    if(argc > 4){
        server_port = atoi(argv[4]);
    }
    int ret = rtspModuleInit();
    if(ret < 0){
        printf("rtspModuleInit error\n");
        return -1;
    }
    // Must be configured first, only for file playback 
    ret = rtspConfigSession(file_reloop_flag, dir_path);
    if(ret < 0){
        printf("rtspConfigSession error\n");
        return -1;
    }
    printf("rtsp://%s:%d/filename\n", SERVER_IP, server_port);
    ret = rtspStartServer(auth, SERVER_IP, server_port, USER, PASSWORD);
    if(ret < 0){
        printf("rtspStartServer error\n");
        return -1;
    }
    rtspStopServer();
    rtspModuleDel();
#else
    printf("RTSP_FILE SERVER not defined\n");
#endif
    return 0;
}
