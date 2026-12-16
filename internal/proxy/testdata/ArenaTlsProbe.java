import java.io.FileInputStream;
import java.net.InetSocketAddress;
import java.net.Socket;
import java.security.KeyStore;
import java.security.cert.CertificateException;
import java.security.cert.CertificateFactory;
import javax.net.ssl.SSLContext;
import javax.net.ssl.SSLHandshakeException;
import javax.net.ssl.SSLParameters;
import javax.net.ssl.SSLSocket;
import javax.net.ssl.TrustManagerFactory;

/** Omit the fifth-argument mode, or supply "-", to use the JVM's original trust store. */
public final class ArenaTlsProbe {
    public static void main(String[] args) throws Exception {
        SSLContext context = SSLContext.getDefault();
        if (args.length == 5 && !"-".equals(args[3])) {
            KeyStore roots = KeyStore.getInstance(KeyStore.getDefaultType());
            roots.load(null, null);
            try (FileInputStream input = new FileInputStream(args[3])) {
                roots.setCertificateEntry("loopback-test", CertificateFactory.getInstance("X.509")
                        .generateCertificate(input));
            }
            TrustManagerFactory manager = TrustManagerFactory.getInstance(TrustManagerFactory.getDefaultAlgorithm());
            manager.init(roots);
            context = SSLContext.getInstance("TLS");
            context.init(null, manager.getTrustManagers(), null);
        }
        boolean reject = args.length == 5 && "reject".equals(args[4]);
        try (Socket tcp = new Socket()) {
            tcp.connect(new InetSocketAddress(args[0], Integer.parseInt(args[1])), 3000);
            tcp.setSoTimeout(3000);
            try (SSLSocket tls = (SSLSocket) context.getSocketFactory()
                    .createSocket(tcp, args[2], Integer.parseInt(args[1]), true)) {
                tls.setEnabledProtocols(new String[] {"TLSv1.2"});
                SSLParameters params = tls.getSSLParameters();
                params.setEndpointIdentificationAlgorithm("HTTPS");
                tls.setSSLParameters(params);
                try {
                    tls.startHandshake();
                } catch (SSLHandshakeException e) {
                    if (reject) {
                        for (Throwable cause = e; cause != null; cause = cause.getCause()) {
                            if (cause instanceof CertificateException) {
                                return;
                            }
                        }
                    }
                    throw e;
                }
                if (reject) {
                    throw new AssertionError("unexpected certificate acceptance");
                }
                System.out.println("PASS: " + tls.getSession().getProtocol() + " verified " + args[2]);
            }
        }
    }
}
